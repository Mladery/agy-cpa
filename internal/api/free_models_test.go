package api

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/ocfree"
)

// provider 认名字也认 base-url：历史上指过独立进程的 8901，现在指进程内的
// /_ocfree，升级期间两份配置都可能出现在同一台机器上。
func TestIsFreeCompatProvider(t *testing.T) {
	cases := []struct {
		name string
		p    config.OpenAICompatibility
		want bool
	}{
		{"按名字", config.OpenAICompatibility{Name: "ocfree"}, true},
		{"名字大小写", config.OpenAICompatibility{Name: " OCFree "}, true},
		{"旧地址", config.OpenAICompatibility{Name: "x", BaseURL: "http://127.0.0.1:8901/v1"}, true},
		{"新地址", config.OpenAICompatibility{Name: "x", BaseURL: "http://127.0.0.1:8317/_ocfree/v1"}, true},
		{"别的 provider", config.OpenAICompatibility{Name: "modelscope", BaseURL: "http://127.0.0.1:18080/v1"}, false},
		{"空", config.OpenAICompatibility{}, false},
	}
	for _, c := range cases {
		if got := isFreeCompatProvider(c.p); got != c.want {
			t.Fatalf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// 对齐只动 free provider：别的 openai-compatibility 条目一个字节都不许变。
func TestApplyFreeModelsAlignsOnlyFreeProvider(t *testing.T) {
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{
		{
			Name:    "ocfree",
			BaseURL: "http://127.0.0.1:8901/v1",
			Models: []config.OpenAICompatibilityModel{
				{Name: "longcat-2.5-free"}, // 上游已下线
				{Name: "tidepool-alpha-free"},
			},
		},
		{
			Name:    "modelscope-qwen-image",
			BaseURL: "http://127.0.0.1:18080/v1",
			Models:  []config.OpenAICompatibilityModel{{Name: "qwen-image"}},
		},
	}}

	details := []ocfree.FreeModel{
		{ID: "big-pickle", Name: "Big Pickle", ContextLength: 200000},
		{ID: "seaglass-alpha-free", Name: "Seaglass Alpha"},
	}
	names, changed := applyFreeModelsToConfig(cfg, details)
	if !changed {
		t.Fatal("应判定为已改动")
	}
	if len(names) != 1 || names[0] != "ocfree" {
		t.Fatalf("被改写的 provider = %v", names)
	}
	free := cfg.OpenAICompatibility[0]
	if len(free.Models) != 2 || free.Models[0].Name != "big-pickle" || free.Models[1].Name != "seaglass-alpha-free" {
		t.Fatalf("free 清单没对齐: %+v", free.Models)
	}
	if free.Models[0].DisplayName != "Big Pickle" || free.Models[0].MaxContextLength != 200000 {
		t.Fatalf("展示字段没带过来: %+v", free.Models[0])
	}
	other := cfg.OpenAICompatibility[1]
	if len(other.Models) != 1 || other.Models[0].Name != "qwen-image" {
		t.Fatalf("别的 provider 被改了: %+v", other.Models)
	}
}

// 第二次调用必须报「没改动」，否则每次刷新都会触发一次全量重注册。
func TestApplyFreeModelsIsIdempotent(t *testing.T) {
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "ocfree",
	}}}
	details := []ocfree.FreeModel{{ID: "big-pickle"}, {ID: "hy4-flash-free"}}
	if _, changed := applyFreeModelsToConfig(cfg, details); !changed {
		t.Fatal("首次应改动")
	}
	if _, changed := applyFreeModelsToConfig(cfg, details); changed {
		t.Fatal("第二次不该再改动")
	}
}

// 兜底清单（embedded）不参与对齐：还没拉到上游时不能拿它去覆盖配置。
func TestApplyFreeModelListSkipsEmbeddedSource(t *testing.T) {
	if ocfree.ModelSource() == "upstream" {
		t.Skip("本包其他测试已把来源推成 upstream")
	}
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name:   "ocfree",
		Models: []config.OpenAICompatibilityModel{{Name: "keep-me"}},
	}}}
	if _, changed := (&Server{}).applyFreeModelList(cfg); changed {
		t.Fatal("来源是 embedded 时不该改配置")
	}
	if cfg.OpenAICompatibility[0].Models[0].Name != "keep-me" {
		t.Fatal("配置被改了")
	}
}
