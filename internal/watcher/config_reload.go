// config_reload.go implements debounced configuration hot reload.
// It detects material changes and reloads clients when the config changes.
package watcher

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/watcher/diff"
	"gopkg.in/yaml.v3"

	log "github.com/sirupsen/logrus"
)

// readFileAuthDir returns the auth-dir literally written in the config file, before any
// resolution against defaults or the mirrored auth directory. An empty result means "the file
// does not carry an auth-dir", which is a legitimate deployment shape (the default directory
// applies) and must not be confused with a file that lost its auth-dir.
func readFileAuthDir(configPath string) string {
	if strings.TrimSpace(configPath) == "" {
		return ""
	}
	data, errRead := os.ReadFile(configPath)
	if errRead != nil {
		return ""
	}
	var probe struct {
		AuthDir string `yaml:"auth-dir"`
	}
	if errUnmarshal := yaml.Unmarshal(data, &probe); errUnmarshal != nil {
		return ""
	}
	return strings.TrimSpace(probe.AuthDir)
}

// configRegressionReason reports why next looks like a damaged rewrite of the active config
// and therefore must not be hot-loaded. It returns "" when the transition is a legitimate
// edit.
//
// A config that suddenly loses its listener port parses without error but describes a broken
// server: the process would keep running with no usable listener. In practice this only comes
// from a truncated or partially written file (observed in production on 2026-10-16), so we
// refuse it and keep the previous configuration. The auth-dir check is deliberately narrower -
// it only fires when the file used to carry an auth-dir and no longer does, because a
// deployment that never sets auth-dir in the file is perfectly valid and must keep
// hot-reloading. An operator who genuinely wants such a change can restart the process, which
// does not go through this path.
func (w *Watcher) configRegressionReason(next *config.Config) string {
	w.clientsMutex.RLock()
	cur := w.config
	lastFileAuthDir := w.lastFileAuthDir
	w.clientsMutex.RUnlock()

	if cur == nil || next == nil {
		return ""
	}
	if cur.Port != 0 && next.Port == 0 {
		return fmt.Sprintf("port regressed %d -> 0", cur.Port)
	}
	if w.mirroredAuthDir == "" && lastFileAuthDir != "" && strings.TrimSpace(next.AuthDir) == "" {
		return fmt.Sprintf("auth-dir regressed %q -> empty", lastFileAuthDir)
	}
	return ""
}

func (w *Watcher) stopConfigReloadTimer() {
	w.configReloadMu.Lock()
	if w.configReloadTimer != nil {
		w.configReloadTimer.Stop()
		w.configReloadTimer = nil
	}
	w.configReloadMu.Unlock()
}

func (w *Watcher) scheduleConfigReload() {
	w.configReloadMu.Lock()
	defer w.configReloadMu.Unlock()
	if w.configReloadTimer != nil {
		w.configReloadTimer.Stop()
	}
	w.configReloadTimer = time.AfterFunc(configReloadDebounce, func() {
		w.configReloadMu.Lock()
		w.configReloadTimer = nil
		w.configReloadMu.Unlock()
		w.reloadConfigIfChanged()
	})
}

// ReloadConfigIfChanged runs the same config reload path used by filesystem events.
func (w *Watcher) ReloadConfigIfChanged() {
	if w == nil {
		return
	}
	w.reloadConfigIfChanged()
}

// AdvanceConfigHash 把当前文件内容的 hash 记为「已应用」，让文件事件当成没变。
//
// 用途是单条 provider 的增量应用（POST/PUT openai-compatibility/item）：那条
// 路径只把变化的部分注册进运行时，没有走 reloadConfig，所以 lastConfigHash 还是
// 旧值。不在这里补一下，文件写入 150 ms 后触发的那次事件会把整份配置重新读一遍
// 并重建所有客户端 —— 增量省下来的时间又被拿回去了。
//
// 只做 hash 记账，不动任何运行时状态：调用它的前提是变更确实已经应用。
func (w *Watcher) AdvanceConfigHash() {
	if w == nil {
		return
	}
	data, err := os.ReadFile(w.configPath)
	if err != nil || len(data) == 0 {
		return
	}
	sum := sha256.Sum256(data)
	w.clientsMutex.Lock()
	w.lastConfigHash = hex.EncodeToString(sum[:])
	w.clientsMutex.Unlock()
}

func (w *Watcher) reloadConfigIfChanged() {
	data, err := os.ReadFile(w.configPath)
	if err != nil {
		log.Errorf("failed to read config file for hash check: %v", err)
		return
	}
	if len(data) == 0 {
		log.Debugf("ignoring empty config file write event")
		return
	}
	sum := sha256.Sum256(data)
	newHash := hex.EncodeToString(sum[:])

	w.clientsMutex.RLock()
	currentHash := w.lastConfigHash
	w.clientsMutex.RUnlock()

	if currentHash != "" && currentHash == newHash {
		log.Debugf("config file content unchanged (hash match), skipping reload")
		return
	}
	log.Infof("config file changed, reloading: %s", w.configPath)
	if w.reloadConfig() {
		finalHash := newHash
		if updatedData, errRead := os.ReadFile(w.configPath); errRead == nil && len(updatedData) > 0 {
			sumUpdated := sha256.Sum256(updatedData)
			finalHash = hex.EncodeToString(sumUpdated[:])
		} else if errRead != nil {
			log.WithError(errRead).Debug("failed to compute updated config hash after reload")
		}
		w.clientsMutex.Lock()
		w.lastConfigHash = finalHash
		w.clientsMutex.Unlock()
		w.persistConfigAsync()
	}
}

func (w *Watcher) reloadConfig() bool {
	log.Debug("=========================== CONFIG RELOAD ============================")
	log.Debugf("starting config reload from: %s", w.configPath)

	newConfig, errLoadConfig := config.LoadConfig(w.configPath)
	if errLoadConfig != nil {
		log.Errorf("failed to reload config: %v", errLoadConfig)
		return false
	}

	// Refuse a config that lost a critical field: parsing succeeds, but applying it would
	// leave the server without a listener or without an auth directory it used to have. The
	// previous configuration stays in effect and the hash is not advanced, so the next file
	// event retries - a repaired file is picked up automatically without a restart.
	if reason := w.configRegressionReason(newConfig); reason != "" {
		log.Errorf("refusing to hot-load damaged config from %s: %s; keeping previous configuration", w.configPath, reason)
		return false
	}

	// Remember what the file said about auth-dir before the value is replaced by the mirrored
	// or default directory; the next reload needs it to tell a loss from an absent value.
	fileAuthDir := strings.TrimSpace(newConfig.AuthDir)

	if w.mirroredAuthDir != "" {
		newConfig.AuthDir = w.mirroredAuthDir
	} else {
		if resolvedAuthDir, errResolveAuthDir := util.ResolveAuthDir(newConfig.AuthDir); errResolveAuthDir != nil {
			log.Errorf("failed to resolve auth directory from config: %v", errResolveAuthDir)
		} else {
			newConfig.AuthDir = resolvedAuthDir
		}
	}

	w.clientsMutex.Lock()
	var oldConfig *config.Config
	_ = yaml.Unmarshal(w.oldConfigYaml, &oldConfig)
	w.oldConfigYaml, _ = yaml.Marshal(newConfig)
	w.config = newConfig
	w.lastFileAuthDir = fileAuthDir
	w.clientsMutex.Unlock()

	var affectedOAuthProviders []string
	if oldConfig != nil {
		_, affectedOAuthProviders = diff.DiffOAuthExcludedModelChanges(oldConfig.OAuthExcludedModels, newConfig.OAuthExcludedModels)
	}

	util.SetLogLevel(newConfig)
	if oldConfig != nil && oldConfig.Debug != newConfig.Debug {
		log.Debugf("log level updated - debug mode changed from %t to %t", oldConfig.Debug, newConfig.Debug)
	}

	if oldConfig != nil {
		details := diff.BuildConfigChangeDetails(oldConfig, newConfig)
		if len(details) > 0 {
			log.Info("config changes detected:")
			for _, d := range details {
				log.Infof("  %s", d)
			}
		} else {
			log.Debugf("no material config field changes detected")
		}
	}

	authDirChanged := oldConfig == nil || oldConfig.AuthDir != newConfig.AuthDir
	retryConfigChanged := oldConfig != nil && (oldConfig.RequestRetry != newConfig.RequestRetry || oldConfig.MaxRetryInterval != newConfig.MaxRetryInterval || oldConfig.MaxRetryCredentials != newConfig.MaxRetryCredentials)
	forceAuthRefresh := oldConfig != nil && (oldConfig.ForceModelPrefix != newConfig.ForceModelPrefix || !reflect.DeepEqual(oldConfig.OAuthModelAlias, newConfig.OAuthModelAlias) || retryConfigChanged)

	log.Infof("config successfully reloaded, triggering client reload")
	w.reloadClients(authDirChanged, affectedOAuthProviders, forceAuthRefresh)
	return true
}
