package config

import "strings"

// KeyModelScope 给个别客户端 key 限定可用模型。
//
// 为什么需要：api-keys 是一个纯字符串数组，任意一把 key 都能调全部模型。
// 对外分发（公益站、灰测）时这把 key 会拿到整个站的模型目录，等于把上游
// 凭证池一起送出去。这个配置段让"某把 key 只能看/只能调某几个模型"成为
// 可配置项，而不是靠另起一个网关。
//
// 未在 key-model-scopes 里列出的 key 完全不受影响 —— 线上 4000 多把存量
// key 的行为必须一个字节都不变。
type KeyModelScope struct {
	// Key 是完整的客户端 key（与 api-keys 里的字符串逐字节相同）。
	Key string `yaml:"key" json:"key"`

	// Models 是白名单，逐字匹配。支持两种通配：
	//   "*"         —— 全部模型（等价于不限制，用于临时放量）
	//   "prefix*"   —— 前缀匹配，例如 "deepseek-*"
	Models []string `yaml:"models" json:"models"`

	// Note 只用于管理面显示，不参与判定。
	Note string `yaml:"note" json:"note,omitempty"`
}

// MatchesModel 判断某个模型名是否在这把 key 的白名单内。
func (s *KeyModelScope) MatchesModel(model string) bool {
	if s == nil {
		return false
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	for _, pattern := range s.Models {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if pattern == "*" {
			return true
		}
		if strings.HasSuffix(pattern, "*") {
			if strings.HasPrefix(model, strings.TrimSuffix(pattern, "*")) {
				return true
			}
			continue
		}
		if pattern == model {
			return true
		}
	}
	return false
}

// IsWildcard 表示这条 scope 没有实质限制（白名单里有 "*"）。
func (s *KeyModelScope) IsWildcard() bool {
	if s == nil {
		return true
	}
	for _, pattern := range s.Models {
		if strings.TrimSpace(pattern) == "*" {
			return true
		}
	}
	return false
}
