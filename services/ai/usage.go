package ai

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"gobot/core"
	"gobot/store/usage"
)

type usageSnapshot struct {
	At    time.Time
	Modes map[string]usage.Aggregate
}
type usageMonitor struct {
	store    *usage.Store
	recorder *usageRecorder
	recent   atomic.Pointer[usageSnapshot]
}

// SetUsageStore is called once at startup, before any model calls. Only the
// bounded recorder is on the response path; aggregation runs on a timer or an
// explicit /usage command. The 30s snapshot below has no reader on the reply
// path since B15: the system prompt must carry no number that changes per call,
// because such a number would break the implicit prefix cache at that byte.
// /usage keeps querying the aggregate table directly.
func (s *Service) SetUsageStore(st *usage.Store) error {
	if st == nil {
		return fmt.Errorf("usage store is nil")
	}
	if s.usage != nil {
		return fmt.Errorf("usage store already attached")
	}
	m := &usageMonitor{store: st}
	if err := m.refresh(context.Background(), s.currentTime()); err != nil {
		return err
	}
	m.recorder = newUsageRecorder(s.cfg.AI.UsageQueueSize, st.Insert)
	s.usage = m
	s.client.usage = m.recorder
	return nil
}

func (m *usageMonitor) refresh(ctx context.Context, now time.Time) error {
	since, until := usageWindow(now, 7)
	rows, err := m.store.Query(ctx, since, until, usage.ByMode)
	if err != nil {
		return err
	}
	snap := &usageSnapshot{At: now, Modes: map[string]usage.Aggregate{}}
	for _, a := range rows {
		snap.Modes[a.Mode] = a
	}
	m.recent.Store(snap)
	return nil
}

func (s *Service) RunUsage(lifetime context.Context) {
	if s.usage == nil {
		return
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-lifetime.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(lifetime, 6*time.Second)
			err := s.usage.refresh(ctx, s.currentTime())
			cancel()
			if err != nil && lifetime.Err() == nil {
				log.Printf("[usage] refresh_failed")
			}
		}
	}
}

// CloseUsage drains accepted samples before main closes the SQLite store.
func (s *Service) CloseUsage() {
	if s.usage != nil {
		s.usage.recorder.close()
	}
}

// Windows include the current local calendar day and preceding days, ending
// at tomorrow's midnight. Today respects bot.timezone_name rather than UTC.
func usageWindow(now time.Time, days int) (int64, int64) {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return day.AddDate(0, 0, 1-days).Unix(), day.AddDate(0, 0, 1).Unix()
}

func usageRate(a usage.Aggregate) string {
	if rate, ok := a.HitRate(); ok {
		return fmt.Sprintf("%.1f%%", rate*100)
	}
	return "样本不足"
}

func knownTokens(n int64) string {
	if n < 0 {
		return "未知"
	}
	return fmt.Sprint(n)
}

func renderUsage(days int, modes, models, providers []usage.Aggregate, dropped, writeErrors uint64) string {
	window := "今日"
	if days != 1 {
		window = fmt.Sprintf("近%d日（含今日）", days)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "模型用量 · %s（全局聚合）\n统计自 B14 落地起；此前数据无法回溯。\n", window)
	b.WriteString("口径：hit_rate = Cached / Prompt；Prompt 含缓存读取与缓存写入（CacheWrite）。\n命中率只用两项成对已知且 Prompt>0 的样本，至少 2 次；缺失为未知。\n")
	for _, mode := range []string{ModeWork, ModeCode} {
		a := usage.Aggregate{Mode: mode, Prompt: -1, Cached: -1}
		for _, v := range modes {
			if v.Mode == mode {
				a = v
				break
			}
		}
		fmt.Fprintf(&b, "\n[%s]\n调用 %d 次，失败 %d 次；已知 Prompt %s token（%d 次）。\n", mode, a.Calls, a.Failures, knownTokens(a.Prompt), a.PromptKnown)
		fmt.Fprintf(&b, "缓存命中率：%s；有效样本 %d 次，Prompt %d，Cached %d。\n", usageRate(a), a.RateCalls, a.RatePrompt, a.RateCached)
		avg := "未知"
		if n, ok := a.AveragePrompt(); ok {
			avg = fmt.Sprintf("%.1f token", n)
		}
		fmt.Fprintf(&b, "平均单次 Prompt：%s；缓存未知/无效样本 %d 次。\n", avg, a.Calls-a.RateCalls)
		if saved, ok := a.EstimatedSavings(0.8); ok {
			fmt.Fprintf(&b, "可观测未命中：%d token；若命中率提升到 80%%，估算可额外缓存 %d token（非金额估算）。\n", a.RatePrompt-a.RateCached, saved)
		} else {
			b.WriteString("未命中量与 80% 目标节省估算：样本不足。\n")
		}
		for _, group := range []struct {
			label string
			rows  []usage.Aggregate
		}{{"Top model", models}, {"Provider", providers}} {
			n := 0
			for _, v := range group.rows {
				if v.Mode != mode {
					continue
				}
				n++
				if n > 3 {
					break
				}
				fmt.Fprintf(&b, "%s：%s；%d 次，已知 Prompt %s（%d 次）；命中率 %s（有效 %d 次，Prompt %d）。\n", group.label, v.Key, v.Calls, knownTokens(v.Prompt), v.PromptKnown, usageRate(v), v.RateCalls, v.RatePrompt)
			}
			if n == 0 {
				fmt.Fprintf(&b, "%s：暂无样本。\n", group.label)
			}
		}
	}
	fmt.Fprintf(&b, "\n本进程采集丢弃 %d 次；写库失败 %d 次（未计入已落库聚合）。\n范围：对话模型及其辅助调用；不含向量、图片/TTS 与外部 ACP。", dropped, writeErrors)
	return b.String()
}

func (s *Service) handleUsage(ctx context.Context, bot *core.Bot, ev *core.Event, arg string) bool {
	days := 1
	switch strings.TrimSpace(arg) {
	case "":
	case "7":
		days = 7
	case "30":
		days = 30
	default:
		bot.Reply(ev, "用法：/usage（今日）或 /usage 7 /usage 30")
		return true
	}
	if s.usage == nil {
		bot.Reply(ev, "用量采集未启用；样本不足。统计自 B14 落地起，历史无法回溯。")
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	since, until := usageWindow(s.currentTime(), days)
	groups := make([][]usage.Aggregate, 0, 3)
	for _, g := range []usage.Group{usage.ByMode, usage.ByModel, usage.ByProvider} {
		rows, err := s.usage.store.Query(ctx, since, until, g)
		if err != nil {
			log.Printf("[usage] query_failed")
			bot.Reply(ev, "用量查询失败，请稍后重试。")
			return true
		}
		groups = append(groups, rows)
	}
	r := s.usage.recorder
	bot.Reply(ev, renderUsage(days, groups[0], groups[1], groups[2], r.dropped.Load(), r.writeErrors.Load()))
	return true
}

// usageSelfDescription 只说明“数字在哪查”，不写任何随调用变化的数字。
//
// 它会被拼进 system prompt，而隐式前缀缓存从第 0 个 token 逐字节匹配：
// 一旦这里带上命中率、有效样本数或快照时间，每次调用都会从该行开始分歧，
// 其后的整段会话历史永远无法命中（B14 真机：单次 Prompt 19724 却只缓存 4437）。
// 完整数字仍由显式 /usage 输出（renderUsage），那条路径不参与缓存。
func (s *Service) usageSelfDescription() string {
	if s.usage == nil {
		return "用量采集未启用（统计自 B14 落地起）"
	}
	return "命中率与样本数见 /usage（默认今日，可查近一周；统计自 B14 落地起）"
}
