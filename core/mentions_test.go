package core

import (
	"errors"
	"strings"
	"testing"
)

type mentionSender struct {
	messages [][]Segment
	calls    int
	failOn   int
	err      error
}

func (s *mentionSender) SendGroupMsg(gid, uid string, msg []Segment) error { return s.record(msg) }
func (s *mentionSender) SendPrivateMsg(uid string, msg []Segment) error    { return s.record(msg) }
func (s *mentionSender) record(msg []Segment) error {
	s.calls++
	s.messages = append(s.messages, msg)
	if s.calls == s.failOn {
		return s.err
	}
	return nil
}

func TestMentionMarkersAcceptPlatformIdentifiers(t *testing.T) {
	bot := NewBot(&Config{})
	defer bot.Shutdown()
	sender := &mentionSender{}
	bot.SetSender(sender)
	for _, text := range []string{"[@昵称(12345)]", "[@昵称（12345）]", "[@ 12345 ]", "[@ABCDEF0123456789]"} {
		segs := bot.MessageSegments("g10", text)
		want := "12345"
		if strings.Contains(text, "ABCDEF") {
			want = "ABCDEF0123456789"
		}
		if len(segs) != 1 || segs[0].Type != "at" || segs[0].Data["qq"] != want {
			t.Fatal(text, segs)
		}
	}
	// Raw CQ codes and the non-identifier "0" stay as plain text.
	segs := bot.MessageSegments("g10", "[CQ:at,qq=all] @昵称 [@0]")
	var raw strings.Builder
	for _, seg := range segs {
		if seg.Type == "at" {
			t.Fatal("interpreted ambiguous/raw text", segs)
		}
		raw.WriteString(seg.Data["text"].(string))
	}
	if raw.String() != "[CQ:at,qq=all] @昵称 [@0]" {
		t.Fatal("raw text changed", raw.String())
	}
}

func TestLongReplyIsSplitIntoOrderedMessages(t *testing.T) {
	bot := NewBot(&Config{})
	defer bot.Shutdown()
	sender := &mentionSender{}
	bot.SetSender(sender)
	long := strings.Repeat("长", 2100)
	bot.Reply(&Event{DetailType: "group", GroupID: "10", UserID: "3"}, long+"\n\n第二段 [@12345]")
	if len(sender.messages) != 3 {
		t.Fatalf("expected three messages, got %d", len(sender.messages))
	}
	var got strings.Builder
	for _, msg := range sender.messages {
		for _, seg := range msg {
			if text, _ := seg.Data["text"].(string); text != "" {
				got.WriteString(text)
			}
		}
	}
	// The mention marker itself is replaced by an at segment; the text around it is kept.
	if got.String() != long+"第二段 " {
		t.Fatal("split lost or reordered content")
	}
	// The mention inside the second paragraph is still converted.
	last := sender.messages[len(sender.messages)-1]
	if last[len(last)-1].Type != "at" || last[len(last)-1].Data["qq"] != "12345" {
		t.Fatal("mention in a later chunk was dropped", last)
	}
}

func TestLongReplyStopsAfterFailedChunk(t *testing.T) {
	bot := NewBot(&Config{})
	defer bot.Shutdown()
	sender := &mentionSender{failOn: 1, err: errors.New("failed")}
	bot.SetSender(sender)
	bot.Reply(&Event{DetailType: "private", UserID: "3"}, strings.Repeat("字", 4500))
	if sender.calls != 1 {
		t.Fatalf("later chunks were sent after a failure: %d calls", sender.calls)
	}
}

func TestSplitMessageChunksKeepsEveryRuneWithinLimit(t *testing.T) {
	for _, limit := range []int{1, 5, 37, 200} {
		text := "第一段比较长需要被切开因为它超过了限制\n继续同一行\n\n第二段\n\n" + strings.Repeat("无换行的长段落", 40)
		chunks := SplitMessageChunks(text, limit)
		if len(chunks) == 0 {
			t.Fatal("no chunks", limit)
		}
		var joined strings.Builder
		for _, chunk := range chunks {
			if n := len([]rune(chunk)); n > limit {
				t.Fatalf("chunk of %d runes exceeds limit %d", n, limit)
			}
			joined.WriteString(strings.TrimSpace(chunk))
		}
		if strings.Join(strings.Fields(joined.String()), "") != strings.Join(strings.Fields(text), "") {
			t.Fatalf("content changed at limit %d", limit)
		}
	}
	if SplitMessageChunks("   ", 10) != nil {
		t.Fatal("blank text produced a chunk")
	}
}
