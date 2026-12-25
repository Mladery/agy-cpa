package ocfree

import (
	"strings"
	"testing"
)

// 免费判据只认结构化字段：type=chat 且输入输出单价都为 0。
// 不看 -free 后缀 —— big-pickle 免费但没后缀，jev-1.13-free 有后缀却不能 chat。
func TestParseFreeModelsUsesPriceAndType(t *testing.T) {
	body := []byte(`{"object":"list","data":[
	  {"id":"big-pickle","name":"Big Pickle","type":"chat","limit":{"context":200000},
	   "cost":{"text":{"input":{"price":0,"cache":{"read":0,"write":0}},"output":{"price":0}}}},
	  {"id":"claude-fable-5","type":"chat","cost":{"text":{"input":{"price":10},"output":{"price":50}}}},
	  {"id":"jev-1.13-free","type":"decision","cost":{"text":{"input":{"price":0},"output":{"price":0}}}},
	  {"id":"hy4-flash-free","type":"chat","cost":{"text":{"input":{"price":0,"cache":{"read":0}},"output":{"price":0}}}}
	]}`)
	models, err := parseFreeModels(body)
	if err != nil {
		t.Fatalf("解析: %v", err)
	}
	if len(models) != 2 {
		t.Fatalf("免费模型数 = %d，应为 2（%+v）", len(models), models)
	}
	if models[0].ID != "big-pickle" || models[1].ID != "hy4-flash-free" {
		t.Fatalf("顺序/内容不对: %+v", models)
	}
	if models[0].ContextLength != 200000 || models[0].Name != "Big Pickle" {
		t.Fatalf("展示字段没带过来: %+v", models[0])
	}
}

// 上游改格式、被中间页拦截、半截响应都会让 data 为空或不合法。
// 这两种情况必须报错，不能返回空清单 —— 空清单一旦被采用，通道等于被清空。
func TestParseFreeModelsRejectsEmptyAndBroken(t *testing.T) {
	if _, err := parseFreeModels([]byte(`{"object":"list","data":[]}`)); err == nil {
		t.Fatal("空 data 应报错")
	}
	if _, err := parseFreeModels([]byte(`<!doctype html>`)); err == nil {
		t.Fatal("非 JSON 应报错")
	}
}

func TestModelsEndpointFromChatPath(t *testing.T) {
	old := path
	defer func() { path = old }()

	path = "/inference/openai/v1/chat/completions"
	if got := modelsEndpoint(); got != "/inference/openai/v1/models" {
		t.Fatalf("got %q", got)
	}
	path = "/openai/v1/chat/completions"
	if got := modelsEndpoint(); got != "/openai/v1/models" {
		t.Fatalf("got %q", got)
	}
	path = ""
	if got := modelsEndpoint(); got != "/inference/openai/v1/models" {
		t.Fatalf("空路径应回落到默认: %q", got)
	}
}

func setTestModels(models []FreeModel, source string) {
	freeMu.Lock()
	freeState.models = models
	freeState.set = freeModelSet(models)
	freeState.source = source
	freeMu.Unlock()
}

// 替换要同时做三件事：装新快照、算出增删、让 IsFreeModel 立刻跟上。
func TestReplaceModelsDiffAndLookup(t *testing.T) {
	setTestModels([]FreeModel{{ID: "old-a"}, {ID: "keep"}}, "upstream")
	defer setTestModels(seedFreeModels().models, "embedded")

	added, removed := replaceModels([]FreeModel{{ID: "keep"}, {ID: "new-b"}}, "upstream")
	if len(added) != 1 || added[0] != "new-b" {
		t.Fatalf("added = %v", added)
	}
	if len(removed) != 1 || removed[0] != "old-a" {
		t.Fatalf("removed = %v", removed)
	}
	if !IsFreeModel("new-b") || !IsFreeModel("KEEP") {
		t.Fatal("新清单的模型应立刻被认成 free（大小写不敏感）")
	}
	if IsFreeModel("old-a") {
		t.Fatal("下线的模型不该再被认成 free")
	}
	if ModelSource() != "upstream" {
		t.Fatalf("source = %q", ModelSource())
	}
	ids := ModelIDs()
	if len(ids) != 2 || !strings.Contains(strings.Join(ids, ","), "new-b") {
		t.Fatalf("ModelIDs = %v", ids)
	}
}
