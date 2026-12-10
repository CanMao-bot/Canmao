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
// explicit /usage command. runtimeSelfDescription reads an immutable snapshot.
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

func (s *Service) usageSelfDescription(mode string) string {
	if s.usage == nil {
		return "样本不足（采集未启用）；统计自 B14 落地起"
	}
	snap := s.usage.recent.Load()
	if snap == nil {
		return "样本不足（聚合尚未就绪）；统计自 B14 落地起"
	}
	a := snap.Modes[mode]
	stale := ""
	if s.currentTime().Sub(snap.At) > time.Minute {
		stale = "；快照已过期，不能代表当前命中率"
	}
	return fmt.Sprintf("近7日 %s；有效 %d 次，Prompt %d；分母含缓存读写；快照 %s（每30秒刷新）%s；统计自 B14 落地起", usageRate(a), a.RateCalls, a.RatePrompt, snap.At.Format("01-02 15:04:05"), stale)
}
