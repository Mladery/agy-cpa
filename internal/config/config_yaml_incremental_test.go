package config

// 增量写的判据只有两条，但都很硬：
//  1. 写出来的文件必须还能被正常解析（不能因为拼接把 YAML 结构搞坏）；
//  2. 结果必须和「整份重写」语义一致（不能只快不对）。
//
// 另外钉住「其它字节一个不动」：增量路径的全部价值就在于不碰 account-rate-limits
// 那 6408 行和 api-keys 那一大段，如果它顺手重排了文件就白做了。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const incrementalSample = `port: 8317
api-keys:
  - sk-a
  - sk-b
account-rate-limits:
  100: 3
  200: 3
openai-compatibility:
  - name: ais-aaaa
    base-url: http://127.0.0.1:8820/v1
    api-key-entries:
      - api-key: cred_aaaa
        proxy-url: direct
    models:
      - name: app/gemini-pro
        alias: ap-aaaa-gemini-pro
  - name: ais-bbbb
    base-url: http://127.0.0.1:8820/v1
    models:
      - name: app/gemini-flash
        alias: ap-bbbb-gemini-flash
remote-management:
  allow-remote: false
`

func writeSample(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func sampleEntry(name string) *OpenAICompatibility {
	return &OpenAICompatibility{
		Name:    name,
		BaseURL: "http://127.0.0.1:8820/v1",
		APIKeyEntries: []OpenAICompatibilityAPIKey{
			{APIKey: "cred_" + name, ProxyURL: "direct"},
		},
		Models: []OpenAICompatibilityModel{
			{Name: "app/gemini-pro", Alias: name + "-gemini-pro"},
		},
	}
}

func loadCompat(t *testing.T, path string) *Config {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("增量写之后这份配置已经解析不了了: %v\n%s", err, raw)
	}
	return &cfg
}

func compatNames(cfg *Config) []string {
	out := make([]string, 0, len(cfg.OpenAICompatibility))
	for _, item := range cfg.OpenAICompatibility {
		out = append(out, item.Name)
	}
	return out
}

// 追加必须落在段的末尾，而且前面那些跟 provider 无关的大段一个字节都不能动。
func TestAppendOpenAICompatibilityEntryKeepsOtherBytes(t *testing.T) {
	path := writeSample(t, incrementalSample)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := AppendOpenAICompatibilityEntry(path, sampleEntry("ais-cccc")); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// provider 段之前的字节必须原样保留（增量路径的全部价值就在于此：
	// api-keys 和 account-rate-limits 那几万行一个字节都不该被碰到）。
	idx := strings.Index(string(before), "remote-management:")
	if idx < 0 {
		t.Fatal("样本里没有 remote-management，测试写错了")
	}
	if prefix := string(before)[:idx]; !strings.HasPrefix(string(after), prefix) {
		t.Fatal("增量写改动了 provider 之外的字节")
	}
	cfg := loadCompat(t, path)
	got := compatNames(cfg)
	want := []string{"ais-aaaa", "ais-bbbb", "ais-cccc"}
	if len(got) != len(want) {
		t.Fatalf("provider 列表 = %v，想要 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("provider 列表 = %v，想要 %v（顺序也要稳定）", got, want)
		}
	}
	if cfg.Port != 8317 || len(cfg.APIKeys) != 2 {
		t.Fatalf("其它设置被改了: port=%d api-keys=%v", cfg.Port, cfg.APIKeys)
	}
}

// 段不存在时要能自己建出来，否则「首次部署还没有任何 provider」这条路径会失败。
func TestAppendOpenAICompatibilityEntryCreatesSection(t *testing.T) {
	path := writeSample(t, "port: 8317\napi-keys:\n  - sk-a\n")
	if err := AppendOpenAICompatibilityEntry(path, sampleEntry("ais-first")); err != nil {
		t.Fatal(err)
	}
	cfg := loadCompat(t, path)
	if len(cfg.OpenAICompatibility) != 1 || cfg.OpenAICompatibility[0].Name != "ais-first" {
		t.Fatalf("没建出段: %+v", cfg.OpenAICompatibility)
	}
	if cfg.Port != 8317 {
		t.Fatalf("port 丢了: %d", cfg.Port)
	}
}

// 流式空数组是合法写法，不能当成「不支持」而拒绝。
func TestAppendOpenAICompatibilityEntryHandlesInlineEmpty(t *testing.T) {
	path := writeSample(t, "port: 8317\nopenai-compatibility: []\nremote-management:\n  allow-remote: false\n")
	if err := AppendOpenAICompatibilityEntry(path, sampleEntry("ais-inline")); err != nil {
		t.Fatal(err)
	}
	cfg := loadCompat(t, path)
	if len(cfg.OpenAICompatibility) != 1 || cfg.OpenAICompatibility[0].Name != "ais-inline" {
		t.Fatalf("没写进去: %+v", cfg.OpenAICompatibility)
	}
	if cfg.RemoteManagement.AllowRemote {
		t.Fatal("后面的顶层键被吃掉了")
	}
}

// 删除中间一条，前后两条都要留着，且顺序不变。
func TestRemoveOpenAICompatibilityEntryKeepsNeighbours(t *testing.T) {
	path := writeSample(t, incrementalSample)
	if err := AppendOpenAICompatibilityEntry(path, sampleEntry("ais-cccc")); err != nil {
		t.Fatal(err)
	}
	if err := RemoveOpenAICompatibilityEntry(path, "ais-bbbb"); err != nil {
		t.Fatal(err)
	}
	cfg := loadCompat(t, path)
	got := compatNames(cfg)
	want := []string{"ais-aaaa", "ais-cccc"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("剩下的 provider = %v，想要 %v", got, want)
	}
	// 条目内部的 models 不能被当成条目边界，否则会连带删掉下一条的开头。
	if len(cfg.OpenAICompatibility[1].Models) != 1 ||
		cfg.OpenAICompatibility[1].Models[0].Alias != "ais-cccc-gemini-pro" {
		t.Fatalf("ais-cccc 的 models 被删歪了: %+v", cfg.OpenAICompatibility[1].Models)
	}
	if cfg.Port != 8317 || len(cfg.AccountRateLimits) != 2 {
		t.Fatalf("其它段被改: port=%d rate-limits=%v", cfg.Port, cfg.AccountRateLimits)
	}
}

func TestRemoveOpenAICompatibilityEntryMissingIsNoop(t *testing.T) {
	path := writeSample(t, incrementalSample)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := RemoveOpenAICompatibilityEntry(path, "ais-不存在"); err != nil {
		t.Fatalf("删不存在的条目返回了错误: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("删不存在的条目却改动了文件")
	}
}

// 等价性：增量写出来的配置，必须和「加进 cfg 再整份重写」得到的配置一致。
// 少了这条，快路径可能一直在写一份错的配置。
func TestAppendMatchesFullRewrite(t *testing.T) {
	incPath := writeSample(t, incrementalSample)
	fullPath := writeSample(t, incrementalSample)

	var full Config
	raw, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &full); err != nil {
		t.Fatal(err)
	}
	entry := sampleEntry("ais-cccc")
	full.OpenAICompatibility = append(full.OpenAICompatibility, *entry)
	if err := SaveConfigPreserveComments(fullPath, &full); err != nil {
		t.Fatal(err)
	}

	if err := AppendOpenAICompatibilityEntry(incPath, entry); err != nil {
		t.Fatal(err)
	}

	incCfg := loadCompat(t, incPath)
	fullCfg := loadCompat(t, fullPath)
	if len(incCfg.OpenAICompatibility) != len(fullCfg.OpenAICompatibility) {
		t.Fatalf("增量 %d 条 vs 整份 %d 条", len(incCfg.OpenAICompatibility), len(fullCfg.OpenAICompatibility))
	}
	for i := range fullCfg.OpenAICompatibility {
		if !reflectDeepEqualCompat(incCfg.OpenAICompatibility[i], fullCfg.OpenAICompatibility[i]) {
			t.Fatalf("第 %d 条 provider 不一致:\n增量 %+v\n整份 %+v",
				i, incCfg.OpenAICompatibility[i], fullCfg.OpenAICompatibility[i])
		}
	}
}

func reflectDeepEqualCompat(a, b OpenAICompatibility) bool {
	if a.Name != b.Name || a.BaseURL != b.BaseURL || a.Prefix != b.Prefix || a.Disabled != b.Disabled {
		return false
	}
	if len(a.APIKeyEntries) != len(b.APIKeyEntries) || len(a.Models) != len(b.Models) {
		return false
	}
	for i := range a.APIKeyEntries {
		if a.APIKeyEntries[i].APIKey != b.APIKeyEntries[i].APIKey ||
			a.APIKeyEntries[i].ProxyURL != b.APIKeyEntries[i].ProxyURL {
			return false
		}
	}
	for i := range a.Models {
		if a.Models[i].Name != b.Models[i].Name || a.Models[i].Alias != b.Models[i].Alias {
			return false
		}
	}
	return true
}

// 拿线上那份真实配置做一次「加一条 → 读回 → 删掉 → 读回」。
// 单元测试用的样本是人写的，线上那份是机器写出来的：缩进、键顺序、注释位置
// 都可能不一样，只有它能证明增量路径在真实文件上不写坏东西。
//
// 用法（在服务器上跑，才不会碰坏生产文件 —— 它只操作副本）：
//
//	CFG_INCR_FILE=/opt/cli-proxy-api/config.yaml ./cfgbench.test -test.run IncrementalAgainstRealConfig
func TestIncrementalAgainstRealConfig(t *testing.T) {
	src := os.Getenv("CFG_INCR_FILE")
	if src == "" {
		t.Skip("未设置 CFG_INCR_FILE")
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("原始配置读不了: %v", err)
	}

	entry := sampleEntry("ais-probe-incremental")
	entry.Models = []OpenAICompatibilityModel{
		{Name: "app/gemini-pro", Alias: "ap-probe-gemini-pro"},
		{Name: "app/gemini-flash", Alias: "ap-probe-gemini-flash"},
	}
	if err := AppendOpenAICompatibilityEntry(path, entry); err != nil {
		t.Fatalf("往真实配置里追加失败: %v", err)
	}
	mid, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("追加之后配置解析不了: %v", err)
	}
	if got, want := len(mid.OpenAICompatibility), len(before.OpenAICompatibility)+1; got != want {
		t.Fatalf("追加后 provider 数 = %d，想要 %d", got, want)
	}
	last := mid.OpenAICompatibility[len(mid.OpenAICompatibility)-1]
	if last.Name != entry.Name || len(last.Models) != 2 {
		t.Fatalf("追加进去的条目不对: %+v", last)
	}
	if last.APIKeyEntries[0].ProxyURL != "direct" {
		t.Fatalf("proxy-url 丢了: %+v", last.APIKeyEntries)
	}

	// 与 provider 无关的大段必须一字不差：api-keys、account-rate-limits 是
	// 整份配置里最重的两块，增量写要是碰了它们就白做了。
	if len(mid.APIKeys) != len(before.APIKeys) {
		t.Fatalf("api-keys 数量变了: %d -> %d", len(before.APIKeys), len(mid.APIKeys))
	}
	if len(mid.AccountRateLimits) != len(before.AccountRateLimits) {
		t.Fatalf("account-rate-limits 数量变了: %d -> %d", len(before.AccountRateLimits), len(mid.AccountRateLimits))
	}
	if mid.Port != before.Port {
		t.Fatalf("port 变了: %d -> %d", before.Port, mid.Port)
	}

	if err := RemoveOpenAICompatibilityEntry(path, entry.Name); err != nil {
		t.Fatalf("从真实配置里删除失败: %v", err)
	}
	after, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("删除之后配置解析不了: %v", err)
	}
	if len(after.OpenAICompatibility) != len(before.OpenAICompatibility) {
		t.Fatalf("删除后 provider 数 = %d，想要回到 %d", len(after.OpenAICompatibility), len(before.OpenAICompatibility))
	}
	for i := range before.OpenAICompatibility {
		if after.OpenAICompatibility[i].Name != before.OpenAICompatibility[i].Name {
			t.Fatalf("第 %d 条名字变了: %q -> %q（删除动到了别的条目）",
				i, before.OpenAICompatibility[i].Name, after.OpenAICompatibility[i].Name)
		}
	}
}

// 不认识的写法必须干脆地拒绝，让上层回退到整份重写 —— 不能猜着写坏配置。
func TestAppendRejectsUnsupportedShape(t *testing.T) {
	path := writeSample(t, "port: 8317\nopenai-compatibility: &anchor\n  - name: ais-x\n    base-url: http://x.invalid/v1\n")
	err := AppendOpenAICompatibilityEntry(path, sampleEntry("ais-y"))
	if err == nil {
		t.Fatal("锚点写法按理要拒绝，结果照写了")
	}
	before, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(before), "&anchor") {
		t.Fatal("拒绝时不该改动原文件")
	}
}

// 删除一行必须真的从文件里消失：RPM 面板里清空一行就是"无限"，而
// mergeMappingPreserve 对 mapping 只加不删，曾经让删掉的账户在重启后带着
// 旧上限回来（面板说无限、文件里还留着 3）。
func TestSaveConfigPreserveCommentsDropsRemovedRateLimitRow(t *testing.T) {
	path := writeSample(t, incrementalSample)
	before := loadCompat(t, path)
	if before.AccountRateLimits["200"] != 3 {
		t.Fatalf("样例没读对: %v", before.AccountRateLimits)
	}

	delete(before.AccountRateLimits, "200")
	before.AccountRateLimits["100"] = 20
	if err := SaveConfigPreserveComments(path, before); err != nil {
		t.Fatal(err)
	}

	after := loadCompat(t, path)
	if _, ok := after.AccountRateLimits["200"]; ok {
		t.Fatalf("被删掉的账户还在文件里: %v", after.AccountRateLimits)
	}
	if after.AccountRateLimits["100"] != 20 {
		t.Fatalf("保留的账户值 = %d, want 20", after.AccountRateLimits["100"])
	}
	if len(after.APIKeys) != 2 {
		t.Fatalf("api-keys 被改坏了: %v", after.APIKeys)
	}
}
