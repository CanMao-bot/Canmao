package ai

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gobot/adapter"
	"gobot/core"
	"gobot/services/autonote"
	"gobot/services/subagent"
)

// 硬线 4：主动消息推送失败（40034105/40054005）或群不允许主动消息时，
// 结论必须写进对应 scope 的记忆层，而不是消失。
type failingSender struct {
	code   int
	allow  bool
	sends  atomic.Int32
	reject bool
}

func (f *failingSender) SendGroupMsg(_, _ string, _ []core.Segment) error {
	f.sends.Add(1)
	if f.reject {
		return &adapter.APIError{Action: "send_group_message", Code: f.code, Message: "fake platform error"}
	}
	return nil
}

func (f *failingSender) SendPrivateMsg(_ string, _ []core.Segment) error {
	f.sends.Add(1)
	if f.reject {
		return &adapter.APIError{Action: "send_private_message", Code: f.code, Message: "fake platform error"}
	}
	return nil
}

func (f *failingSender) ProactiveAllowed(context.Context, string) (bool, error) { return f.allow, nil }

type okRunner struct{}

func (okRunner) Run(context.Context, subagent.RunRequest) (subagent.RunResult, error) {
	return subagent.RunResult{Summary: "结论 OK", Output: "完整输出 OK"}, nil
}

func noteContains(t *testing.T, root, marker string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr == nil && strings.Contains(string(data), marker) {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestPushFailureFallsBackToScopedMemory(t *testing.T) {
	cases := []struct {
		name   string
		sender *failingSender
	}{
		{"code-40034105", &failingSender{code: 40034105, allow: true, reject: true}},
		{"code-40054005", &failingSender{code: 40054005, allow: true, reject: true}},
		{"allow-proactive-false", &failingSender{code: 0, allow: false, reject: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := securityFixture(t)
			s.bot.SetSender(tc.sender)
			root := t.TempDir()
			noteSvc := autonote.New(autonote.Config{Root: root})
			s.SetNotes(noteSvc)

			mgr := subagent.New(subagent.Config{})
			mgr.SetRunner(okRunner{})
			mgr.SetDeliverer(subagentDelivery{svc: s})
			ctx, cancel := context.WithCancel(context.Background())
			mgr.Start(ctx)
			defer func() {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer stopCancel()
				_ = mgr.Stop(stopCtx)
				cancel()
			}()

			marker := "FALLBACK-MARKER-" + tc.name
			spec := subagent.Spec{
				Task:    "后台任务 " + marker,
				Scope:   subagent.Scope{Kind: "group", GroupID: "7"},
				ActorID: "1",
				Notify:  true,
			}
			task, err := mgr.Spawn(spec, 0)
			if err != nil {
				t.Fatal(err)
			}
			done, ok := mgr.Wait(context.Background(), task.ID, 30*time.Second)
			if !ok {
				t.Fatal("任务未结束")
			}
			if done.Delivery.Pushed {
				t.Fatal("推送应当失败")
			}
			if done.Delivery.FallbackPath == "" {
				t.Fatalf("推送失败必须降级写记忆层，delivery=%+v", done.Delivery)
			}
			if !noteContains(t, root, marker) {
				t.Fatalf("记忆层里找不到结论 %s", marker)
			}
			if tc.name == "allow-proactive-false" && tc.sender.sends.Load() != 0 {
				t.Fatalf("allow_proactive_msg=false 时不应尝试发送，实际发送 %d 次", tc.sender.sends.Load())
			}
		})
	}
}

// 推送成功时不应写降级笔记（避免重复）。
func TestPushSuccessDoesNotWriteFallback(t *testing.T) {
	s := securityFixture(t)
	sender := &failingSender{code: 0, allow: true, reject: false}
	s.bot.SetSender(sender)
	root := t.TempDir()
	s.SetNotes(autonote.New(autonote.Config{Root: root}))

	mgr := subagent.New(subagent.Config{})
	mgr.SetRunner(okRunner{})
	mgr.SetDeliverer(subagentDelivery{svc: s})
	ctx, cancel := context.WithCancel(context.Background())
	mgr.Start(ctx)
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		_ = mgr.Stop(stopCtx)
		cancel()
	}()
	task, err := mgr.Spawn(subagent.Spec{
		Task: "成功的后台任务", Scope: subagent.Scope{Kind: "group", GroupID: "7"}, ActorID: "1", Notify: true,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	done, ok := mgr.Wait(context.Background(), task.ID, 30*time.Second)
	if !ok || !done.Delivery.Pushed {
		t.Fatalf("应推送成功: %+v", done)
	}
	if done.Delivery.FallbackPath != "" {
		t.Fatalf("推送成功不应写降级笔记: %s", done.Delivery.FallbackPath)
	}
	if sender.sends.Load() == 0 {
		t.Fatal("没有实际发送")
	}
}
