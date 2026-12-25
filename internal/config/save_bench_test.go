package config

// 一次「上传一份凭证」在 CPA 侧到底花在哪里：拆开量。
//
// 背景：Discord 门户每上传一份 AIS 凭证就建一个 openai-compatibility provider，
// 而 PUT /v0/management/openai-compatibility 是整份替换 —— 一次请求要跑
// SaveConfigPreserveComments（4 次整份 YAML 编解码）+ CloneForRuntime（深拷贝）。
// 线上 config.yaml 已经 376 KB，1 核机上单次 PUT 约 0.5 s，且配置锁是全局的。
//
// 这个 bench 拿线上那份配置当输入，把每一步单独计时，避免在没数据的情况下猜
// 优化点。用法（放在服务器上跑，才代表 1 核机）：
//
//	CFG_BENCH_FILE=/opt/cli-proxy-api/config.yaml ./cfgbench.test -test.bench=. -test.benchtime=5x
//
// 不在服务器上跑也可以，但绝对数字只能当比例看。

import (
	"os"
	"strconv"
	"testing"

	"gopkg.in/yaml.v3"
)

func benchConfigFile(b *testing.B) string {
	b.Helper()
	path := os.Getenv("CFG_BENCH_FILE")
	if path == "" {
		b.Skip("未设置 CFG_BENCH_FILE")
	}
	return path
}

// BenchmarkLoadConfig 是进程启动时的成本：读文件 + 全量 parse。
func BenchmarkLoadConfig(b *testing.B) {
	path := benchConfigFile(b)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := LoadConfig(path); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkYAMLNodeRoundTrip 只量 SaveConfigPreserveComments 里那 4 次
// YAML 编解码中的前两次（原文 → AST，cfg → bytes）。
func BenchmarkYAMLNodeRoundTrip(b *testing.B) {
	path := benchConfigFile(b)
	data, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var node yaml.Node
		if err := yaml.Unmarshal(data, &node); err != nil {
			b.Fatal(err)
		}
		if _, err := yaml.Marshal(cfg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCloneForRuntime 是每次 persist 之后那份全量深拷贝的成本。
func BenchmarkCloneForRuntime(b *testing.B) {
	path := benchConfigFile(b)
	cfg, err := LoadConfig(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if cfg.CloneForRuntime() == nil {
			b.Fatal("nil clone")
		}
	}
}

// BenchmarkSaveConfigPreserveComments 是完整的一次管理写：量的是「上传一份凭证」
// 真正付的钱。每轮只改最后一条 provider 的名字，数组长度不变，避免输入越跑越大。
func BenchmarkSaveConfigPreserveComments(b *testing.B) {
	path := benchConfigFile(b)
	dir := b.TempDir()
	work := dir + "/config.yaml"
	original, err := os.ReadFile(path)
	if err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(work, original, 0o600); err != nil {
		b.Fatal(err)
	}
	cfg, err := LoadConfig(work)
	if err != nil {
		b.Fatal(err)
	}
	if len(cfg.OpenAICompatibility) == 0 {
		b.Skip("配置里没有 openai-compatibility，量不到目标路径")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		last := &cfg.OpenAICompatibility[len(cfg.OpenAICompatibility)-1]
		last.Name = "ais-bench-" + strconv.Itoa(i%997)
		if err := SaveConfigPreserveComments(work, cfg); err != nil {
			b.Fatal(err)
		}
	}
}
