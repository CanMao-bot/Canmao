package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"gobot/core"
)

// decodeQQJSON keeps numeric identifiers exact instead of rounding them through float64.
func decodeQQJSON(data []byte, target interface{}) error {
	if !json.Valid(data) {
		return fmt.Errorf("无效的 JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	return decoder.Decode(target)
}

var qqActionPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// canonicalQQAction normalizes a catalog name. Names are matched exactly; the
// catalog is the only authority for what can be called.
func canonicalQQAction(action string) (string, error) {
	action = strings.ToLower(strings.TrimSpace(action))
	if !qqActionPattern.MatchString(action) {
		return "", fmt.Errorf("无效的 QQ 接口名")
	}
	return action, nil
}

func searchQQActions(query string) []core.QQAction {
	words := strings.Fields(strings.ToLower(query))
	var result []core.QQAction
	for _, a := range core.QQActions {
		haystack := strings.ToLower(a.Name + " " + a.Summary + " " + a.Description + " " + strings.Join(a.Tags, " "))
		match := true
		for _, word := range words {
			if !strings.Contains(haystack, word) {
				match = false
				break
			}
		}
		if match {
			result = append(result, a)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

// qqJSONPointer resolves RFC 6901 paths without interpreting user input as a path
// on the local filesystem. Empty pointer selects the entire JSON value.
func qqJSONPointer(v interface{}, pointer string) (interface{}, error) {
	if pointer == "" {
		return v, nil
	}
	if !strings.HasPrefix(pointer, "/") {
		return nil, fmt.Errorf("JSON pointer 必须以 / 开头")
	}
	for _, part := range strings.Split(pointer[1:], "/") {
		// Reject malformed escapes rather than silently selecting a different key.
		for i := 0; i < len(part); i++ {
			if part[i] == '~' {
				if i+1 >= len(part) || (part[i+1] != '0' && part[i+1] != '1') {
					return nil, fmt.Errorf("无效的 JSON pointer 转义")
				}
				i++
			}
		}
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch node := v.(type) {
		case map[string]interface{}:
			var ok bool
			v, ok = node[part]
			if !ok {
				return nil, fmt.Errorf("JSON pointer 字段不存在: %s", part)
			}
		case []interface{}:
			var index int
			if _, err := fmt.Sscanf(part, "%d", &index); err != nil || fmt.Sprint(index) != part || index < 0 || index >= len(node) {
				return nil, fmt.Errorf("JSON pointer 数组下标无效")
			}
			v = node[index]
		default:
			return nil, fmt.Errorf("JSON pointer 不能继续访问标量")
		}
	}
	return v, nil
}
