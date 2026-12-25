package api

// free 通道（ocfree）模型清单的运行时对齐。
//
// 背景：ocfree 的模型清单是活的 —— 上游 /inference/openai/v1/models 会随灰度
// 批次增删。但配置里 openai-compatibility 的 models 是静态 YAML，改一次要
// 手写、要重启、还要和上游对得上，三件事都容易漏。实测 11-29：配置里躺着
// longcat-2.5-free / tidepool-alpha-free 两条早就下线的模型，而新上的
// seaglass-alpha-free 一个地方都没有。
//
// 所以这里把「上游清单」当成唯一真相，运行时把配置条目对齐过去：
//
//	ocfree 拉到清单 → applyFreeModelList 改内存 cfg
//	                → incrementalProviderReload 重注册模型与 auth
//
// 只改内存，不写盘：配置文件里那份名单是给人看的备份，重启后第一次刷新
// （25 秒）会重新对齐。写盘会带来「服务端偷偷改用户配置」的问题，不做。

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/ocfree"
	log "github.com/sirupsen/logrus"
)

// freeCompatProvider 是 free 通道在 openai-compatibility 里的名字。
const freeCompatProvider = "ocfree"

// freeModelApplyMu 串行化 cfg.OpenAICompatibility[].Models 的改写。管理端
// 同一时刻也可能在改同一份 cfg，两处都改会有丢更新。
var freeModelApplyMu sync.Mutex

// isFreeCompatProvider 认名字，也认 base-url。历史上这个 provider 指过
// 127.0.0.1:8901（独立 ocfree 进程），现在指 /_ocfree（进程内）。
// 两种写法都要认，否则升级期间会漏掉正在跑的那一份。
func isFreeCompatProvider(p config.OpenAICompatibility) bool {
	if strings.EqualFold(strings.TrimSpace(p.Name), freeCompatProvider) {
		return true
	}
	base := strings.ToLower(strings.TrimSpace(p.BaseURL))
	if base == "" {
		return false
	}
	return strings.Contains(base, "/_ocfree") ||
		strings.Contains(base, "127.0.0.1:8901") ||
		strings.Contains(base, "localhost:8901")
}

// applyFreeModelList 把 cfg 里 free provider 的模型条目对齐到 ocfree 当前快照。
// 返回被改写的 provider 名与被改动标志。
func (s *Server) applyFreeModelList(cfg *config.Config) ([]string, bool) {
	if s == nil || cfg == nil {
		return nil, false
	}
	// 兜底清单不参与对齐：它只保证「一次都没拉到上游」时通道还能用，
	// 拿它去覆盖配置可能反而砍掉配置里更新的条目。
	if ocfree.ModelSource() != "upstream" {
		return nil, false
	}
	return applyFreeModelsToConfig(cfg, ocfree.ModelDetails())
}

// applyFreeModelsToConfig 是实际的对齐逻辑，与 ocfree 的状态解耦，便于直接测。
func applyFreeModelsToConfig(cfg *config.Config, details []ocfree.FreeModel) ([]string, bool) {
	if cfg == nil || len(details) == 0 {
		return nil, false
	}
	freeModelApplyMu.Lock()
	defer freeModelApplyMu.Unlock()

	var (
		touched []string
		changed bool
	)
	for i := range cfg.OpenAICompatibility {
		p := &cfg.OpenAICompatibility[i]
		if !isFreeCompatProvider(*p) {
			continue
		}
		if sameFreeModelSet(p.Models, details) {
			continue
		}
		want := make([]config.OpenAICompatibilityModel, 0, len(details))
		for _, m := range details {
			entry := config.OpenAICompatibilityModel{Name: m.ID}
			if m.Name != "" {
				entry.DisplayName = m.Name
			}
			if m.ContextLength > 0 {
				entry.MaxContextLength = m.ContextLength
			}
			want = append(want, entry)
		}
		before := len(p.Models)
		p.Models = want
		touched = append(touched, strings.TrimSpace(p.Name))
		changed = true
		log.Infof("free 通道模型清单已对齐 ocfree（provider=%s）：%d → %d 条", p.Name, before, len(want))
	}
	return touched, changed
}

// sameFreeModelSet 判断配置条目是否已经与快照一致：只看 name 集合，
// 展示字段的差异不值得触发一次全量重注册。
func sameFreeModelSet(models []config.OpenAICompatibilityModel, details []ocfree.FreeModel) bool {
	if len(models) != len(details) {
		return false
	}
	want := make(map[string]struct{}, len(details))
	for _, m := range details {
		want[strings.ToLower(strings.TrimSpace(m.ID))] = struct{}{}
	}
	for _, m := range models {
		key := strings.ToLower(strings.TrimSpace(m.Name))
		if _, ok := want[key]; !ok {
			return false
		}
		delete(want, key)
	}
	return len(want) == 0
}

// onFreeModelsChanged 是 ocfree 清单变化的回调：改内存 cfg，然后走增量重载
// 把模型 id 与 provider 的 auth 一起重建。不重启进程、不重读配置文件。
func (s *Server) onFreeModelsChanged(added, removed []string) {
	if s == nil || s.cfg == nil {
		return
	}
	names, changed := s.applyFreeModelList(s.cfg)
	if !changed {
		return
	}
	if s.incrementalProviderReload != nil && len(names) > 0 {
		s.incrementalProviderReload(context.Background(), s.cfg, names)
	}
	log.Infof("free 通道已热更新：新增 %v，下线 %v", added, removed)
}

// handleFreeModelsStatus 返回 free 通道当前清单与刷新状态。
func (s *Server) handleFreeModelsStatus(c *gin.Context) {
	status := ocfree.ModelsStatus()
	if s != nil && s.cfg != nil {
		for i := range s.cfg.OpenAICompatibility {
			p := &s.cfg.OpenAICompatibility[i]
			if !isFreeCompatProvider(*p) {
				continue
			}
			status["provider"] = strings.TrimSpace(p.Name)
			status["base_url"] = p.BaseURL
			status["configured"] = len(p.Models)
			status["disabled"] = p.Disabled
			break
		}
		status["enabled"] = s.cfg.Ocfree.Enabled
	}
	c.JSON(http.StatusOK, status)
}

// handleFreeModelsRefresh 立刻拉一次上游清单并热应用。
func (s *Server) handleFreeModelsRefresh(c *gin.Context) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	added, removed, err := ocfree.RefreshModels(ctx)
	if err != nil {
		c.JSON(http.StatusBadGateway, gin.H{
			"error":  err.Error(),
			"status": ocfree.ModelsStatus(),
		})
		return
	}
	names, applied := s.applyFreeModelList(s.cfg)
	if applied && s.incrementalProviderReload != nil && len(names) > 0 {
		s.incrementalProviderReload(ctx, s.cfg, names)
	}
	c.JSON(http.StatusOK, gin.H{
		"added":    added,
		"removed":  removed,
		"applied":  applied,
		"provider": names,
		"status":   ocfree.ModelsStatus(),
	})
}
