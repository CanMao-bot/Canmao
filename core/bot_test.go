package core

import (
	"testing"
)

func TestReplyShortMessageNormal(t *testing.T) {
	cfg := &Config{}
	bot := NewBot(cfg)
	sent := ""
	sender := &testSender{sendGroup: func(gid, uid string, msg []Segment) error {
		sent = msg[0].Data["text"].(string)
		return nil
	}}
	bot.SetSender(sender)
	ev := &Event{Type: "message", DetailType: "group", GroupID: "1", UserID: "2"}
	bot.Reply(ev, "短消息")
	if sent != "短消息" {
		t.Fatalf("短消息应普通发送, got %q", sent)
	}
}

type testSender struct {
	sendGroup   func(gid, uid string, msg []Segment) error
	sendPrivate func(uid string, msg []Segment) error
}

func (t *testSender) SendGroupMsg(gid, uid string, msg []Segment) error {
	if t.sendGroup != nil {
		return t.sendGroup(gid, uid, msg)
	}
	return nil
}
func (t *testSender) SendPrivateMsg(uid string, msg []Segment) error {
	if t.sendPrivate != nil {
		return t.sendPrivate(uid, msg)
	}
	return nil
}

func TestReplyID(t *testing.T) {
	// 无 reply 段
	ev := &Event{Message: []Segment{TextSegment("hi")}}
	if ev.ReplyID() != "" {
		t.Fatalf("无 reply 段应返回空串, got %q", ev.ReplyID())
	}
	ev = &Event{Message: []Segment{
		{Type: "reply", Data: map[string]interface{}{"id": "ROBOT1.0_abc"}},
		TextSegment("回复"),
	}}
	if ev.ReplyID() != "ROBOT1.0_abc" {
		t.Fatalf("应返回被引用消息的标识, got %q", ev.ReplyID())
	}
	// 非字符串值按原样转成文本
	ev = &Event{Message: []Segment{{Type: "reply", Data: map[string]interface{}{"id": int64(6789)}}}}
	if ev.ReplyID() != "6789" {
		t.Fatalf("数值 id 应转为文本, got %q", ev.ReplyID())
	}
}

func TestAtIDs(t *testing.T) {
	ev := &Event{Message: []Segment{
		{Type: "at", Data: map[string]interface{}{"qq": "10001"}},
		TextSegment(" "),
		{Type: "at", Data: map[string]interface{}{"qq": "all"}},
		{Type: "at", Data: map[string]interface{}{"qq": 20002}},
	}}
	ids := ev.AtIDs()
	if len(ids) != 2 || ids[0] != "10001" || ids[1] != "20002" {
		t.Fatalf("AtIDs 应返回 [10001 20002], got %v", ids)
	}
	ev2 := &Event{Message: []Segment{TextSegment("hi")}}
	if q := ev2.AtIDs(); len(q) != 0 {
		t.Fatalf("无 at 段应为空, got %v", q)
	}
}

func TestIsMentioned(t *testing.T) {
	ev := &Event{Message: []Segment{{Type: "at", Data: map[string]interface{}{"qq": "SELF"}}}}
	if !ev.IsMentioned("SELF") || ev.IsMentioned("OTHER") {
		t.Fatal("explicit mention should match the given identifier only")
	}
	all := &Event{Message: []Segment{{Type: "at", Data: map[string]interface{}{"qq": "all"}}}}
	if !all.IsMentioned("SELF") {
		t.Fatal("whole-group mention should count")
	}
	flagged := &Event{Mentioned: true}
	if !flagged.IsMentioned("") {
		t.Fatal("platform mention flag should count")
	}
}

func TestParseAtSegments(t *testing.T) {
	// 无标记返回 nil
	if segs := parseAtSegments("普通文本"); segs != nil {
		t.Fatalf("无标记应返回 nil, got %v", segs)
	}

	segs := parseAtSegments("你好 [@12345] 在吗 [@全体成员] 收到")
	// text, at(12345), text, at(all), text
	if len(segs) != 5 {
		t.Fatalf("应切出 5 段, got %d: %v", len(segs), segs)
	}
	if segs[0].Type != "text" || segs[0].Data["text"] != "你好 " {
		t.Fatalf("第1段应为 text, got %v", segs[0])
	}
	if segs[1].Type != "at" || segs[1].Data["qq"] != "12345" {
		t.Fatalf("第2段应为 at(12345), got %v", segs[1])
	}
	if segs[3].Type != "at" || segs[3].Data["qq"] != "all" {
		t.Fatalf("第4段应为 at(all), got %v", segs[3])
	}
	if segs[4].Type != "text" || segs[4].Data["text"] != " 收到" {
		t.Fatalf("第5段应为 text, got %v", segs[4])
	}
}

func TestReplyGroupAtMark(t *testing.T) {
	bot := NewBot(&Config{})
	var got []Segment
	sender := &testSender{sendGroup: func(gid, uid string, msg []Segment) error {
		got = msg
		return nil
	}}
	bot.SetSender(sender)
	ev := &Event{Type: "message", DetailType: "group", GroupID: "1", UserID: "2"}
	bot.Reply(ev, "好的 [@10001] 马上处理")
	if len(got) != 3 || got[1].Type != "at" || got[1].Data["qq"] != "10001" {
		t.Fatalf("群聊回复应切出 at 段, got %v", got)
	}
}

func TestReplyPrivateNoAtParse(t *testing.T) {
	bot := NewBot(&Config{})
	var got []Segment
	sender := &testSender{sendPrivate: func(uid string, msg []Segment) error {
		got = msg
		return nil
	}}
	bot.SetSender(sender)
	ev := &Event{Type: "message", DetailType: "private", UserID: "2"}
	bot.Reply(ev, "好的 [@10001]")
	if len(got) != 1 || got[0].Type != "text" || got[0].Data["text"] != "好的 [@10001]" {
		t.Fatalf("私聊应保持纯文本, got %v", got)
	}
}

func TestFeatureOn(t *testing.T) {
	// nil 视为开启
	if !FeatureOn(nil) {
		t.Fatal("nil 应视为开启")
	}
	on, off := true, false
	if !FeatureOn(&on) {
		t.Fatal("true 应为开启")
	}
	if FeatureOn(&off) {
		t.Fatal("false 应为关闭")
	}
}

func TestReplyGroupAtSendDisabled(t *testing.T) {
	// at_send 关闭时, 群聊回复保持纯文本单段
	off := false
	cfg := &Config{Features: FeaturesConfig{AtSend: &off}}
	bot := NewBot(cfg)
	var got []Segment
	sender := &testSender{sendGroup: func(gid, uid string, msg []Segment) error {
		got = msg
		return nil
	}}
	bot.SetSender(sender)
	ev := &Event{Type: "message", DetailType: "group", GroupID: "1", UserID: "2"}
	bot.Reply(ev, "好的 [@10001] 马上处理")
	if len(got) != 1 || got[0].Type != "text" || got[0].Data["text"] != "好的 [@10001] 马上处理" {
		t.Fatalf("at_send 关闭应保持纯文本, got %v", got)
	}
}
