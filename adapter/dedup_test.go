package adapter

import (
	"encoding/json"
	"testing"

	"gobot/core"
)

func inboundEventJSON(t *testing.T, id, user, content, timestamp string) []byte {
	t.Helper()
	payload := map[string]interface{}{
		"id":           id,
		"author":       map[string]interface{}{"id": user, "member_openid": user, "username": "甲"},
		"content":      content,
		"group_openid": "G10",
		"timestamp":    timestamp,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func receiveEvents(bot *QQBot, kind string, raws ...[]byte) []*core.Event {
	var got []*core.Event
	bot.onEvent = func(ev *core.Event) { got = append(got, ev) }
	for i, raw := range raws {
		bot.onMessageEvent(kind, raw, "OUT"+string(rune('0'+i)))
	}
	return got
}

// 关键回归点: 同一个人连发两条相同文本必须算两条。
func TestSameUserSameTextWithDifferentTimestampIsTwoMessages(t *testing.T) {
	bot, _ := newTestBot(t)
	got := receiveEvents(bot, eventGroupMessage,
		inboundEventJSON(t, "M1", "U1", "收到，我马上去办。", "2026-12-09T10:00:00+08:00"),
		inboundEventJSON(t, "M2", "U1", "收到，我马上去办。", "2026-12-09T10:00:03+08:00"),
	)
	if len(got) != 2 {
		t.Fatalf("相同文本的正常连发被误杀: got %d 条", len(got))
	}
}

// 合并转发的副本: ID 不同但发送者/正文/时间一致, 只算一条。
func TestDuplicateContentWithDifferentIDIsDropped(t *testing.T) {
	bot, _ := newTestBot(t)
	got := receiveEvents(bot, eventGroupMessage,
		inboundEventJSON(t, "M1", "U1", "这是一段被转发的正文。", "2026-12-09T10:00:00+08:00"),
		inboundEventJSON(t, "M2", "U1", "这是一段被转发的正文。", "2026-12-09T10:00:00+08:00"),
	)
	if len(got) != 1 {
		t.Fatalf("内容指纹未拦住重复副本: got %d 条", len(got))
	}
	if got[0].MessageID != "M1" {
		t.Fatalf("保留了错误的消息: %q", got[0].MessageID)
	}
}

func TestSameContentDifferentSenderIsNotDuplicate(t *testing.T) {
	bot, _ := newTestBot(t)
	got := receiveEvents(bot, eventGroupMessage,
		inboundEventJSON(t, "M1", "U1", "+1", "2026-12-09T10:00:00+08:00"),
		inboundEventJSON(t, "M2", "U2", "+1", "2026-12-09T10:00:00+08:00"),
	)
	if len(got) != 2 {
		t.Fatalf("不同发送者的相同文本被误杀: got %d 条", len(got))
	}
}

func TestSameMessageIDIsStillDropped(t *testing.T) {
	bot, _ := newTestBot(t)
	raw := inboundEventJSON(t, "M1", "U1", "你好", "2026-12-09T10:00:00+08:00")
	got := receiveEvents(bot, eventGroupMessage, raw, raw)
	if len(got) != 1 {
		t.Fatalf("重复消息 ID 未去重: got %d 条", len(got))
	}
}

// 正文为空的纯附件消息不参与内容去重: 同一秒发两张图是两件事。
func TestEmptyContentAttachmentIsNotDedupedByFingerprint(t *testing.T) {
	bot, _ := newTestBot(t)
	makeRaw := func(id, url string) []byte {
		raw, err := json.Marshal(map[string]interface{}{
			"id":           id,
			"author":       map[string]interface{}{"id": "U1", "member_openid": "U1", "username": "甲"},
			"content":      "",
			"group_openid": "G10",
			"timestamp":    "2026-12-09T10:00:00+08:00",
			"attachments":  []map[string]interface{}{{"url": url, "content_type": "image/png", "filename": "a.png"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	got := receiveEvents(bot, eventGroupMessage, makeRaw("M1", "https://example.com/1.png"), makeRaw("M2", "https://example.com/2.png"))
	if len(got) != 2 {
		t.Fatalf("纯附件消息被内容指纹误杀: got %d 条", len(got))
	}
}

func TestInboundContentFingerprint(t *testing.T) {
	m := inboundMessage{ID: "M1", Content: "同一段", Timestamp: "2026-12-09T10:00:00+08:00"}
	base := inboundContentFingerprint(eventGroupMessage, "G10", "U1", m)
	if base == "" || base != inboundContentFingerprint(eventGroupMessage, "G10", "U1", m) {
		t.Fatal("指纹不稳定")
	}
	if base == inboundContentFingerprint(eventGroupMessage, "G10", "U2", m) {
		t.Fatal("不同发送者指纹相同")
	}
	if base == inboundContentFingerprint(eventGroupMessage, "G11", "U1", m) {
		t.Fatal("不同群指纹相同")
	}
	other := m
	other.Timestamp = "2026-12-09T10:00:01+08:00"
	if base == inboundContentFingerprint(eventGroupMessage, "G10", "U1", other) {
		t.Fatal("不同秒的消息指纹相同")
	}
	if inboundContentFingerprint(eventGroupMessage, "G10", "U1", inboundMessage{Content: "  "}) != "" {
		t.Fatal("空正文应跳过内容指纹")
	}
	if inboundContentFingerprint(eventGroupMessage, "G10", "U1", inboundMessage{Content: "同一段"}) != "" {
		t.Fatal("缺失时间戳时应跳过去重(宁可漏拦不可误杀)")
	}
}