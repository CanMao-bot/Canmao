package ai

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"gobot/core"
	"gobot/store/session"
	"gobot/store/usage"
)

func attachTestUsage(t *testing.T, s *Service) *usage.Store {
	t.Helper()
	st, err := usage.New(t.TempDir(), usage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetUsageStore(st); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s.CloseUsage()
		if err := st.Close(); err != nil {
			t.Error(err)
		}
	})
	return st
}

func TestUsageCommandWindowsAndSamples(t *testing.T) {
	s := securityFixture(t)
	st := attachTestUsage(t, s)
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 13, 0, 0, 0, loc)
	s.now = func() time.Time { return now }
	add := func(at time.Time, mode string, cached int64) {
		t.Helper()
		err := st.Insert(core.ModelUsage{TS: at.Unix(), Mode: mode, Provider: "local-provider", Model: "local-model", ModelTokens: core.ModelTokens{Prompt: 1000, Cached: cached, CacheWrite: -1, Completion: 100, Reasoning: -1, Total: 1100, RawShape: "openai"}})
		if err != nil {
			t.Fatal(err)
		}
	}
	add(now, ModeWork, 0) // one explicit zero MUST say insufficient.
	add(now.AddDate(0, 0, -2), ModeWork, 500)
	add(now.AddDate(0, 0, -20), ModeCode, 500)
	for _, tc := range []struct {
		arg   string
		group bool
		want  []string
	}{
		{"", true, []string{"今日", "[work]", "调用 1 次", "缓存命中率：样本不足", "[code]", "调用 0 次", "Prompt 含缓存读取与缓存写入", "统计自 B14 落地起", "Top model：local-model", "Provider：local-provider", "至少 2 次"}},
		{"7", false, []string{"近7日", "调用 2 次", "缓存命中率：25.0%", "平均单次 Prompt：1000.0 token", "未命中：1500 token", "估算可额外缓存 1100 token"}},
		{"30", true, []string{"近30日", "[code]", "调用 1 次", "有效样本 1 次，Prompt 1000，Cached 500"}},
		{"1", false, []string{"用法：/usage"}},
	} {
		gid := ""
		if tc.group {
			gid = "10"
		}
		ev := securityEvent("1", gid, "/usage "+tc.arg)
		if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
			t.Fatal("/usage not dispatched")
		}
		out := nextReply(t, s)
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Fatalf("arg=%q missing %q: %s", tc.arg, want, out)
			}
		}
		if tc.arg == "" && strings.Contains(out, "0.0%") {
			t.Fatalf("one miss became 0%%: %s", out)
		}
		if strings.Contains(out, "|") {
			t.Fatalf("QQ output must be plain text: %s", out)
		}
	}
}

func TestUsageWindowTimezoneBoundaries(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 1, 0, 0, 0, loc)
	for _, days := range []int{1, 7, 30} {
		since, until := usageWindow(now, days)
		wantStart := time.Date(2026, 12, 10, 0, 0, 0, 0, loc).AddDate(0, 0, 1-days)
		if since != wantStart.Unix() || until != time.Date(2026, 12, 11, 0, 0, 0, 0, loc).Unix() {
			t.Fatalf("days=%d %d %d", days, since, until)
		}
	}
}

func TestUsageRuntimeReadsSnapshotWithoutSQLite(t *testing.T) {
	s := securityFixture(t)
	st, err := usage.New(t.TempDir(), usage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetUsageStore(st); err != nil {
		t.Fatal(err)
	}
	defer s.CloseUsage()
	now := s.currentTime()
	for i := 0; i < 2; i++ {
		if err := st.Insert(core.ModelUsage{TS: now.Unix(), Mode: ModeCode, Provider: "p", Model: "m", ModelTokens: core.ModelTokens{Prompt: 100, Cached: 40, CacheWrite: -1, Completion: -1, Reasoning: -1, Total: -1}}); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.usage.refresh(context.Background(), now); err != nil {
		t.Fatal(err)
	}
	// A closed database proves self-description cannot query the table per turn.
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	out := s.runtimeSelfDescription(&session.Session{Mode: ModeCode})
	for _, want := range []string{"当前会话 mode: code", "近7日 40.0%", "有效 2 次，Prompt 200", "分母含缓存读写", "每30秒刷新", "统计自 B14 落地起"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q: %s", want, out)
		}
	}
	if out := s.usageSelfDescription(ModeWork); !strings.Contains(out, "样本不足") {
		t.Fatal(out)
	}
}

func TestUsageCollectionActuallyPersistsThroughBoundedQueue(t *testing.T) {
	s := securityFixture(t)
	st := attachTestUsage(t, s)
	installTestModel(t, s, func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":100,"prompt_tokens_details":{"cached_tokens":60}}}`); err != nil {
			t.Error(err)
		}
	})
	ses, err := s.session.GetCurrent("private", "", "1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.session.SetMode(ses.ID, ModeCode); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err = s.client.Complete(core.WithUsageSession(context.Background(), ses.ID), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	s.CloseUsage()
	rows, err := st.Query(context.Background(), 0, time.Now().Add(time.Hour).Unix(), usage.ByModel)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Mode != ModeCode || rows[0].Calls != 2 || rows[0].RatePrompt != 200 || rows[0].RateCached != 120 {
		t.Fatalf("rows=%+v", rows)
	}
	if err = s.usage.refresh(context.Background(), s.currentTime()); err != nil {
		t.Fatal(err)
	}
	s.handleUsage(context.Background(), s.bot, securityEvent("1", "", "/usage"), "")
	if got := nextReply(t, s); !strings.Contains(got, "60.0%") {
		t.Fatal(got)
	}
}

func TestUsageCommandUnavailableFailureAndLossCounters(t *testing.T) {
	s := securityFixture(t)
	s.handleUsage(context.Background(), s.bot, securityEvent("1", "", "/usage"), "")
	if out := nextReply(t, s); !strings.Contains(out, "样本不足") {
		t.Fatal(out)
	}
	out := renderUsage(1, nil, nil, nil, 7, 2)
	if !strings.Contains(out, "采集丢弃 7 次；写库失败 2 次") || strings.Contains(out, "0.0%") {
		t.Fatal(out)
	}
	st, err := usage.New(t.TempDir(), usage.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetUsageStore(st); err != nil {
		t.Fatal(err)
	}
	defer s.CloseUsage()
	if err = st.Close(); err != nil {
		t.Fatal(err)
	}
	s.handleUsage(context.Background(), s.bot, securityEvent("1", "", "/usage"), "")
	if out := nextReply(t, s); !strings.Contains(out, "用量查询失败") {
		t.Fatal(out)
	}
}
