package config

// openai-compatibility 的单条增量写盘。
//
// 为什么需要它：PutOpenAICompat 是整份替换，走 persistLocked →
// SaveConfigPreserveComments，而那个函数每次都要「读原文 parse 成 AST、把整份 cfg
// marshal 成 YAML、再 parse 一遍、深合并、再序列化、落盘」—— 4 次整份编解码。
// 2026-10-25 在线上那台 1 核机上用真实配置量过：
//
//	SaveConfigPreserveComments   899 ms/op   78 MB/op
//	YAML 节点往返（其中一半）      265 ms/op
//	LoadConfig（reload 时的读）    789 ms/op
//
// 而 Discord 门户是「一份凭证一个 provider」：放量时上传 100 份凭证，就是 100 次
// 整份重写 ≈ 90 秒的纯 CPU，还要叠上同样次数的全量 reload。1 核机上这就是
// 「土豆」的全部来源。
//
// 这里换成文本级操作：定位 openai-compatibility 段，只把一条 provider 拼进去 /
// 抠出来，其它字节一个不动。成本是「读一次 + 写一次文件」，毫秒级。
//
// 刻意做得保守：任何一条无法 100% 确定的形态（流式写法、锚点、缩进异常）都返回
// ErrIncrementalUnsupported，由调用方回退到整份重写。增量是快路径，不是唯一路径。

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ErrIncrementalUnsupported 表示这份配置的写法不适合做文本级增量，
// 调用方应当回退到 SaveConfigPreserveComments。
var ErrIncrementalUnsupported = errors.New("config: 该片段的写法不支持增量写入")

const openAICompatKey = "openai-compatibility"

// AppendOpenAICompatibilityEntry 把一条 provider 追加到 openai-compatibility 段末尾。
//
// 写盘走「同目录 temp + rename」，和 config 其它写入路径一致：读到半份配置会让
// 进程按残缺配置热重载（2026-10-16 线上就因此丢过监听端口）。
func AppendOpenAICompatibilityEntry(configFile string, entry *OpenAICompatibility) error {
	if entry == nil {
		return errors.New("config: 追加的条目为空")
	}
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return err
	}
	block, err := locateSection(raw, openAICompatKey)
	if err != nil {
		return err
	}
	patch, err := renderOpenAICompatEntry(entry, block.itemIndent)
	if err != nil {
		return err
	}
	var out []byte
	if block.missingKey {
		// 整段不存在：在文件尾补一个键再挂条目。
		base := raw
		if len(base) > 0 && !bytes.HasSuffix(base, []byte("\n")) {
			base = append(base, '\n')
		}
		buf := bytes.NewBuffer(base)
		buf.WriteString(openAICompatKey)
		buf.WriteString(":\n")
		buf.WriteString(patch)
		out = buf.Bytes()
	} else {
		buf := bytes.NewBuffer(make([]byte, 0, len(raw)+len(patch)+64))
		// 流式空数组（openai-compatibility: []）要先换成块形式。
		if block.inlineEmpty {
			buf.Write(raw[:block.inlineValueStart])
			buf.WriteByte('\n')
			buf.WriteString(patch)
			buf.Write(raw[block.blockEnd:])
		} else {
			buf.Write(raw[:block.insertAt])
			if block.needNewline {
				buf.WriteByte('\n')
			}
			buf.WriteString(patch)
			buf.Write(raw[block.insertAt:])
		}
		out = buf.Bytes()
	}
	if err := atomicWriteConfig(configFile, out); err != nil {
		return err
	}
	return nil
}

// ReplaceOpenAICompatibilityEntry 原位替换一条 provider；找不到同名条目时退化成追加。
//
// 「原位」是有意义的：CPA 的 provider 顺序决定了同等条件下的路由偏好，
// 而且配置文件每次重排都会让运维看不懂 diff。
func ReplaceOpenAICompatibilityEntry(configFile string, entry *OpenAICompatibility) error {
	if entry == nil {
		return errors.New("config: 替换的条目为空")
	}
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return err
	}
	block, err := locateSection(raw, openAICompatKey)
	if err != nil {
		return err
	}
	if block.missingKey || block.inlineEmpty {
		return AppendOpenAICompatibilityEntry(configFile, entry)
	}
	start, end, found, err := findEntryRange(raw, block, strings.TrimSpace(entry.Name))
	if err != nil {
		return err
	}
	if !found {
		return AppendOpenAICompatibilityEntry(configFile, entry)
	}
	patch, err := renderOpenAICompatEntry(entry, block.itemIndent)
	if err != nil {
		return err
	}
	buf := bytes.NewBuffer(make([]byte, 0, len(raw)-end+start+len(patch)+16))
	buf.Write(raw[:start])
	buf.WriteString(patch)
	buf.Write(raw[end:])
	return atomicWriteConfig(configFile, buf.Bytes())
}

// RemoveOpenAICompatibilityEntry 按 name 摘掉一条 provider。
//
// 找不到同名条目时返回 nil —— 删除是幂等的，调用方不该因为「本来就没有」而失败。
func RemoveOpenAICompatibilityEntry(configFile, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("config: 要删除的 provider 没有 name")
	}
	raw, err := os.ReadFile(configFile)
	if err != nil {
		return err
	}
	block, err := locateSection(raw, openAICompatKey)
	if err != nil {
		return err
	}
	if block.missingKey || block.inlineEmpty {
		return nil
	}
	start, end, found, err := findEntryRange(raw, block, name)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	buf := bytes.NewBuffer(make([]byte, 0, len(raw)))
	buf.Write(raw[:start])
	buf.Write(raw[end:])
	return atomicWriteConfig(configFile, buf.Bytes())
}

// sectionLocation 描述 openai-compatibility 段在原文里的位置。
type sectionLocation struct {
	missingKey       bool
	inlineEmpty      bool
	inlineValueStart int // inlineEmpty 时，流式值的起点
	blockEnd         int // 段的结束偏移（第一个顶层键或文件尾）
	insertAt         int // 追加条目的偏移
	itemIndent       string
	needNewline      bool // 追加前要先补一个换行（文件最后一行没换行符）
}

// locateSection 找出顶层键 section 的块边界。
//
// 只认「列 0 的 `key:`」这一种形态；缩进写法、锚点、多行标量都当不支持。
func locateSection(raw []byte, section string) (sectionLocation, error) {
	var loc sectionLocation
	lineStart := 0
	keyLine := -1
	keyLineEnd := 0
	for lineStart <= len(raw) {
		lineEnd := bytes.IndexByte(raw[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(raw)
		} else {
			lineEnd += lineStart
		}
		line := raw[lineStart:lineEnd]
		if keyLine < 0 {
			if rest, ok := topLevelKey(line, section); ok {
				keyLine = lineStart
				keyLineEnd = lineEnd
				if value := inlineValue(rest); value != "" {
					if value != "[]" && value != "{}" {
						return loc, ErrIncrementalUnsupported
					}
					loc.inlineEmpty = true
					loc.inlineValueStart = lineStart + len(section) + 1
					loc.blockEnd = lineEnd
					if loc.blockEnd < len(raw) {
						loc.blockEnd++
					}
					loc.itemIndent = "  "
					return loc, nil
				}
			}
		}
		if lineEnd == len(raw) {
			break
		}
		lineStart = lineEnd + 1
	}
	if keyLine < 0 {
		loc.missingKey = true
		loc.itemIndent = "  "
		return loc, nil
	}

	// 从键的下一行开始找块尾：第一个非空、非注释且列 0 的行。
	loc.itemIndent = ""
	loc.blockEnd = len(raw)
	lastContentEnd := keyLineEnd
	lineStart = keyLineEnd + 1
	for lineStart <= len(raw) {
		lineEnd := bytes.IndexByte(raw[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(raw)
		} else {
			lineEnd += lineStart
		}
		line := raw[lineStart:lineEnd]
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 && line[0] != ' ' && line[0] != '\t' && line[0] != '#' {
			loc.blockEnd = lineStart
			break
		}
		if len(trimmed) > 0 && trimmed[0] != '#' {
			lastContentEnd = lineEnd
			if loc.itemIndent == "" {
				if indent, ok := itemIndentOf(line); ok {
					loc.itemIndent = indent
				}
			}
		}
		if lineEnd == len(raw) {
			break
		}
		lineStart = lineEnd + 1
	}
	if loc.itemIndent == "" {
		loc.itemIndent = "  "
	}
	loc.insertAt = lastContentEnd
	if loc.insertAt < len(raw) && raw[loc.insertAt] == '\n' {
		loc.insertAt++
	} else {
		loc.needNewline = true
	}
	return loc, nil
}

// topLevelKey 判断这一行是不是「列 0 的 section:」。
func topLevelKey(line []byte, section string) (string, bool) {
	if len(line) == 0 || line[0] == ' ' || line[0] == '\t' {
		return "", false
	}
	if !bytes.HasPrefix(line, []byte(section)) {
		return "", false
	}
	rest := line[len(section):]
	if len(rest) == 0 || rest[0] != ':' {
		return "", false
	}
	return string(rest[1:]), true
}

// inlineValue 取冒号后面的内容，去掉注释和空白。
func inlineValue(rest string) string {
	rest = strings.TrimSpace(rest)
	if idx := strings.IndexByte(rest, '#'); idx >= 0 {
		rest = strings.TrimSpace(rest[:idx])
	}
	return rest
}

// itemIndentOf 取序列项「- 」的缩进。
func itemIndentOf(line []byte) (string, bool) {
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			continue
		case '-':
			if i == 0 {
				return "", true
			}
			return string(line[:i]), true
		default:
			return "", false
		}
	}
	return "", false
}

// findEntryRange 定位某条 provider 在原文里的 [start, end)。
//
// 边界只看「缩进等于条目缩进的 `- `」行 —— 条目内部（比如 models 下面）也有
// `- name:`，它们的缩进更深，不能当边界，否则会把下一条的名字当成自己的。
func findEntryRange(raw []byte, block sectionLocation, name string) (int, int, bool, error) {
	itemIndent := block.itemIndent
	prefix := itemIndent + "- "
	start := -1
	lineStart := 0
	for lineStart < block.blockEnd {
		lineEnd := bytes.IndexByte(raw[lineStart:], '\n')
		if lineEnd < 0 || lineStart+lineEnd > block.blockEnd {
			lineEnd = block.blockEnd
		} else {
			lineEnd += lineStart
		}
		line := raw[lineStart:lineEnd]
		if bytes.HasPrefix(line, []byte(prefix)) {
			if start >= 0 {
				return start, lineStart, true, nil
			}
			rest := string(line[len(prefix):])
			if entryNameMatches(rest, name) {
				start = lineStart
			}
		}
		if lineEnd == block.blockEnd {
			break
		}
		lineStart = lineEnd + 1
	}
	if start < 0 {
		return 0, 0, false, nil
	}
	end := block.blockEnd
	// 顺带吃掉条目后面的空行，避免连续解绑积累出一串空行。
	for end < len(raw) && raw[end] == '\n' {
		next := bytes.IndexByte(raw[end+1:], '\n')
		if next < 0 {
			break
		}
		if len(bytes.TrimSpace(raw[end+1:end+1+next])) != 0 {
			break
		}
		end += next + 1
	}
	return start, end, true, nil
}

// entryNameMatches 判断 `- ` 之后这一段是不是 name: <目标>。
func entryNameMatches(rest, name string) bool {
	rest = strings.TrimSpace(rest)
	if !strings.HasPrefix(rest, "name:") {
		return false
	}
	value := strings.TrimSpace(strings.TrimPrefix(rest, "name:"))
	if idx := strings.IndexByte(value, '#'); idx >= 0 {
		value = strings.TrimSpace(value[:idx])
	}
	value = strings.Trim(value, `"'`)
	return value == name
}

// renderOpenAICompatEntry 把一条 provider 渲染成 2 空格缩进的 YAML 序列项。
func renderOpenAICompatEntry(entry *OpenAICompatibility, indent string) (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(entry); err != nil {
		_ = enc.Close()
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	body := strings.TrimSuffix(buf.String(), "\n")
	if strings.HasPrefix(body, "---\n") {
		body = strings.TrimPrefix(body, "---\n")
	}
	if strings.TrimSpace(body) == "" {
		return "", ErrIncrementalUnsupported
	}
	lines := strings.Split(body, "\n")
	var out strings.Builder
	out.Grow(len(body) + len(indent)*len(lines) + 16)
	for i, line := range lines {
		if i == 0 {
			out.WriteString(indent)
			out.WriteString("- ")
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}
		out.WriteString(indent)
		out.WriteString("  ")
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String(), nil
}

// atomicWriteConfig 同目录 temp + rename，权限 0600（配置里有 API key）。
func atomicWriteConfig(configFile string, body []byte) error {
	dir := filepath.Dir(configFile)
	temp, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer func() {
		_ = os.Remove(name)
	}()
	if _, err := temp.Write(body); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return err
	}
	if err := os.Rename(name, configFile); err != nil {
		return fmt.Errorf("rename config: %w", err)
	}
	return nil
}
