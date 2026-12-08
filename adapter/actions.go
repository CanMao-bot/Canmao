package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"gobot/core"
)

// pathParamNames 把路径模板的占位符映射到调用时的参数名。
var pathParamNames = map[string]string{
	"group_openid":  "group_id",
	"member_openid": "user_id",
	"user_openid":   "user_id",
	"message_id":    "message_id",
}

var pathPlaceholder = regexp.MustCompile(`\{([a-z_]+)\}`)

func stringValue(v interface{}) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case json.Number:
		return value.String()
	case bool:
		return strconv.FormatBool(value)
	default:
		return fmt.Sprint(value)
	}
}

func intValue(v interface{}) int {
	n, _ := strconv.ParseFloat(stringValue(v), 64)
	return int(n)
}

func boolValue(v interface{}) bool {
	switch value := v.(type) {
	case bool:
		return value
	case string:
		b, _ := strconv.ParseBool(value)
		return b
	case float64:
		return value != 0
	}
	return false
}

func stringParam(params map[string]interface{}, name string) (string, error) {
	value, ok := params[name]
	if !ok {
		return "", fmt.Errorf("缺少参数 %s", name)
	}
	text := strings.TrimSpace(stringValue(value))
	if text == "" {
		return "", fmt.Errorf("参数 %s 不能为空", name)
	}
	return text, nil
}

// fillPath 用参数填充路径模板, 返回未使用的参数。
func fillPath(template string, params map[string]interface{}) (string, map[string]interface{}, error) {
	rest := make(map[string]interface{}, len(params))
	for key, value := range params {
		rest[key] = value
	}
	var missing []string
	path := pathPlaceholder.ReplaceAllStringFunc(template, func(placeholder string) string {
		name := pathParamNames[strings.Trim(placeholder, "{}")]
		value, err := stringParam(params, name)
		if err != nil {
			missing = append(missing, name)
			return ""
		}
		delete(rest, name)
		return pathID(value)
	})
	if len(missing) > 0 {
		return "", nil, fmt.Errorf("缺少路径参数 %s", strings.Join(missing, ", "))
	}
	return path, rest, nil
}

func queryValues(params map[string]interface{}) url.Values {
	query := url.Values{}
	for key, value := range params {
		if text := stringValue(value); text != "" {
			query.Set(key, text)
		}
	}
	return query
}

// stringList 读取字符串数组参数, 兼容单个字符串。
func stringList(v interface{}) []string {
	switch value := v.(type) {
	case []interface{}:
		var out []string
		for _, item := range value {
			if text := strings.TrimSpace(stringValue(item)); text != "" {
				out = append(out, text)
			}
		}
		return out
	case []string:
		return append([]string(nil), value...)
	case string:
		if text := strings.TrimSpace(value); text != "" {
			return []string{text}
		}
	}
	return nil
}

// normalizeKeyboard 统一按钮键盘结构。真机实测(2026-12-08)只有
// keyboard.content.row_btns[].btns[] 被平台接受, 写成 content.rows[].buttons[]
// 会返回 40011000「请求数据异常」。调用方(含 qq_call_api 的原始 JSON)仍可能传旧键名,
// 这里统一改写, 避免把实测被拒的结构发给平台。
func normalizeKeyboard(v interface{}) (map[string]interface{}, error) {
	keyboard, ok := v.(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("keyboard 必须是 JSON 对象")
	}
	out := make(map[string]interface{}, len(keyboard))
	for key, value := range keyboard {
		out[key] = value
	}
	content, ok := keyboard["content"].(map[string]interface{})
	if !ok {
		// 省略 content 时允许把行直接写在 keyboard 顶层。
		content = map[string]interface{}{}
		for _, key := range []string{"row_btns", "rows"} {
			if value, exists := keyboard[key]; exists {
				content[key] = value
				delete(out, key)
			}
		}
	}
	rows, ok := content["row_btns"]
	if !ok {
		rows = content["rows"]
	}
	items, ok := rows.([]interface{})
	if !ok || len(items) == 0 {
		return nil, fmt.Errorf("keyboard.content.row_btns 必须是非空数组")
	}
	normalized := make([]interface{}, 0, len(items))
	for _, item := range items {
		row, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("keyboard 的每一行必须是 JSON 对象")
		}
		btns, ok := row["btns"]
		if !ok {
			btns = row["buttons"]
		}
		list, ok := btns.([]interface{})
		if !ok || len(list) == 0 {
			return nil, fmt.Errorf("keyboard 的每一行都需要非空的 btns 数组")
		}
		cleaned := make(map[string]interface{}, len(row))
		for key, value := range row {
			if key != "buttons" {
				cleaned[key] = value
			}
		}
		cleaned["btns"] = list
		normalized = append(normalized, cleaned)
	}
	normalizedContent := make(map[string]interface{}, len(content))
	for key, value := range content {
		if key == "rows" || key == "row_btns" {
			continue
		}
		normalizedContent[key] = value
	}
	normalizedContent["row_btns"] = normalized
	out["content"] = normalizedContent
	return out, nil
}

// sendPayload 取出发送消息类接口的请求体。msg_id 与 msg_seq 由适配层按被动回复
// 规则维护, 不接受调用方直接指定。
func sendPayload(params map[string]interface{}) (map[string]interface{}, error) {
	payload := map[string]interface{}{}
	for _, key := range []string{"content", "markdown", "media"} {
		if value, ok := params[key]; ok && value != nil {
			payload[key] = value
		}
	}
	if value, ok := params["keyboard"]; ok && value != nil {
		keyboard, err := normalizeKeyboard(value)
		if err != nil {
			return nil, err
		}
		payload["keyboard"] = keyboard
	}
	if raw, ok := params["msg_type"]; ok && raw != nil {
		payload["msg_type"] = intValue(raw)
	} else if _, ok := payload["markdown"]; ok {
		payload["msg_type"] = 2
	} else if _, ok := payload["media"]; ok {
		payload["msg_type"] = 7
	} else {
		payload["msg_type"] = 0
	}
	if payload["msg_type"] == 0 {
		if text, _ := payload["content"].(string); strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("文本消息的 content 不能为空")
		}
	}
	return payload, nil
}

func emptyResult(err error) (json.RawMessage, error) {
	if err != nil {
		return nil, err
	}
	return json.RawMessage("{}"), nil
}

// CallQQAPI 执行 core.QQActions 中的一条接口。接口名与参数说明以该清单为准。
func (c *QQBot) CallQQAPI(ctx context.Context, name string, params map[string]interface{}) (json.RawMessage, error) {
	action, ok := core.QQActionByName(name)
	if !ok {
		return nil, fmt.Errorf("不支持的 QQ 接口: %s", name)
	}
	if params == nil {
		params = map[string]interface{}{}
	}
	switch action.Name {
	case "set_group_ban":
		groupID, err := stringParam(params, "group_id")
		if err != nil {
			return nil, err
		}
		userID, err := stringParam(params, "user_id")
		if err != nil {
			return nil, err
		}
		duration := intValue(params["duration"])
		if duration < 0 {
			return nil, fmt.Errorf("duration 不能为负数")
		}
		return emptyResult(c.ban(ctx, groupID, userID, duration))
	case "set_group_kick":
		groupID, err := stringParam(params, "group_id")
		if err != nil {
			return nil, err
		}
		userID, err := stringParam(params, "user_id")
		if err != nil {
			return nil, err
		}
		return emptyResult(c.kick(ctx, groupID, userID))
	case "set_group_add_request":
		flag, err := stringParam(params, "flag")
		if err != nil {
			return nil, err
		}
		reason, _ := params["reason"].(string)
		return emptyResult(c.approveRequest(ctx, flag, boolValue(params["approve"]), reason))
	case "set_group_blacklist":
		groupID, err := stringParam(params, "group_id")
		if err != nil {
			return nil, err
		}
		op, err := stringParam(params, "op")
		if err != nil {
			return nil, err
		}
		if op != "add" && op != "del" {
			return nil, fmt.Errorf("op 只能为 add 或 del")
		}
		ids := stringList(params["user_ids"])
		if len(ids) == 0 || len(ids) > 20 {
			return nil, fmt.Errorf("user_ids 需要 1 到 20 个成员标识")
		}
		var out json.RawMessage
		err = c.call(ctx, http.MethodPost, "/v2/groups/"+pathID(groupID)+"/member_blacklist", action.Name, nil,
			map[string]interface{}{"op": op, "member_openids": ids}, &out)
		return out, err
	case "send_group_message", "send_private_message":
		idName := "group_id"
		if action.Name == "send_private_message" {
			idName = "user_id"
		}
		id, err := stringParam(params, idName)
		if err != nil {
			return nil, err
		}
		payload, err := sendPayload(params)
		if err != nil {
			return nil, err
		}
		target := sendTarget{groupID: id}
		if action.Name == "send_private_message" {
			target = sendTarget{userID: id}
		}
		out, err := c.postMessage(ctx, target, payload)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]interface{}{"id": out.ID})
	}

	path, rest, err := fillPath(action.Path, params)
	if err != nil {
		return nil, err
	}
	var body interface{}
	var query url.Values
	if action.Method == http.MethodGet {
		query = queryValues(rest)
	} else {
		body = rest
	}
	var out json.RawMessage
	if err := c.call(ctx, action.Method, path, action.Name, query, body, &out); err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		out = json.RawMessage("{}")
	}
	return out, nil
}
