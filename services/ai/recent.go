package ai

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"gobot/core"
)

// recordGroupMsg keeps bounded, recent text independently of AI sessions. Copy
// snapshots under the same mutex so concurrent group ingress cannot mutate them.
func (s *Service) recordGroupMsg(groupID string, role string, sender string, content string) {
	if role == "assistant" && s.interjections != nil {
		s.interjections.botSpoke(groupID)
	}
	content = strings.TrimSpace(content)
	if content == "" || strings.HasPrefix(content, "/") {
		return
	}
	content = truncateInterjectionText(content, 600)
	s.recentMu.Lock()
	defer s.recentMu.Unlock()
	if s.recentMsgs == nil {
		s.recentMsgs = map[string][]recentMsg{}
	}
	if _, ok := s.recentMsgs[groupID]; !ok && len(s.recentMsgs) >= 256 {
		var oldest string
		var at time.Time
		for id, msgs := range s.recentMsgs {
			if len(msgs) == 0 || at.IsZero() || msgs[len(msgs)-1].at.Before(at) {
				oldest = id
				if len(msgs) > 0 {
					at = msgs[len(msgs)-1].at
				}
			}
		}
		delete(s.recentMsgs, oldest)
	}
	buf := s.recentMsgs[groupID]
	if n := len(buf); n > 0 {
		last := buf[n-1]
		if last.role == role && last.sender == sender && last.content == content {
			return
		}
	}
	buf = append(buf, recentMsg{role: role, sender: sender, content: content, at: time.Now()})
	if len(buf) > recentMsgLimit {
		buf = buf[len(buf)-recentMsgLimit:]
	}
	s.recentMsgs[groupID] = buf
}

func (s *Service) recentGroupContext(groupID string, limit int) []Message {
	s.recentMu.Lock()
	buf := append([]recentMsg(nil), s.recentMsgs[groupID]...)
	s.recentMu.Unlock()
	if limit > 0 && len(buf) > limit {
		buf = buf[len(buf)-limit:]
	}
	var parts []string
	for _, msg := range buf {
		if time.Since(msg.at) > 10*time.Minute {
			continue
		}
		who := fmt.Sprintf("用户%s", msg.sender)
		if msg.role == "assistant" {
			who = "你(机器人)"
		}
		parts = append(parts, fmt.Sprintf("[%s] %s: %s", msg.at.In(s.botLocation()).Format("15:04:05"), who, msg.content))
	}
	if len(parts) == 0 {
		return nil
	}
	return []Message{NewTextMessage("user", "以下是按时间排序的最近群聊数据，最后一条是最新消息：\n"+strings.Join(parts, "\n"))}
}

func truncateInterjectionText(text string, limit int) string {
	r := []rune(text)
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return text
}

// Preserve the existing mood/punishment policy, but keep network operations out
// of the passive ingress path. Targets still come only from the real event.
func (s *Service) observePassiveMood(ctx context.Context, ev *core.Event) {
	if s.moodMgr == nil || !s.cfg.Mood.Enabled {
		return
	}
	if state := s.moodMgr.ruleBasedDetect(ev.Text()); state != nil &&
		(state.Value < s.moodMgr.punishMoodThreshold || state.Emotion == "angry") {
		s.moodMgr.NoteAggressor(ev.GroupID, ev.UserID)
	}
	if !s.cfg.Mood.Proactive || !s.moodMgr.CountPunishCheckpoint(ev.GroupID) {
		return
	}
	ctx = core.WithEvent(ctx, ev)
	ctx = context.WithValue(ctx, groupAIGuardKey{}, true)
	s.enqueueBackground(ctx, "mood_management", 8*time.Second, func(ctx context.Context) {
		if ctx.Err() != nil || !s.groupAIEnabled(ev.GroupID) {
			return
		}
		if punished, desc := s.moodMgr.MaybePunishAggressor(ev.GroupID); punished && desc != "" {
			if err := s.bot.Sender.SendGroupMsg(ev.GroupID, "", []core.Segment{core.TextSegment("😠 " + desc)}); err == nil {
				s.recordGroupMsg(ev.GroupID, "assistant", "", "😠 "+desc)
			}
			log.Printf("[mood] management_executed")
		}
	})
}
