package subagent

import (
	"context"
	"strings"
	"testing"
	"time"
)

type fixedRunner struct{ result RunResult }

func (r fixedRunner) Run(context.Context, RunRequest) (RunResult, error) { return r.result, nil }

type captureDeliverer struct{ delivered chan Task }

func (d captureDeliverer) Deliver(_ context.Context, t Task) Delivery {
	select {
	case d.delivered <- t:
	default:
	}
	return Delivery{Pushed: true}
}

// partial 是终态，但必须回投；undetermined 同样不能算成功。
func TestPartialAndUndeterminedOutcomesAreTerminalAndDelivered(t *testing.T) {
	for _, status := range []Status{StatusPartial, StatusUndetermined} {
		t.Run(string(status), func(t *testing.T) {
			m, _ := startManager(t, Config{})
			m.SetRunner(fixedRunner{result: RunResult{
				Summary: "部分完成：模型 429，已完成 2 轮",
				Output:  "已完成 2 轮、3 次工具调用；缺：收尾",
				Outcome: status,
			}})
			delivered := make(chan Task, 1)
			m.SetDeliverer(captureDeliverer{delivered: delivered})

			task, err := m.Spawn(Spec{
				Task:   "一个会部分完成的任务-" + string(status),
				Scope:  Scope{Kind: "private", UserID: "u1"},
				Notify: true,
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			done, ok := m.Wait(context.Background(), task.ID, 2*time.Second)
			if !ok {
				t.Fatal("任务没有结束")
			}
			if done.Status != status || !done.Status.Terminal() {
				t.Fatalf("终态 = %s, want %s (terminal)", done.Status, status)
			}
			if !strings.Contains(done.Summary, "部分完成") {
				t.Fatalf("结论丢失: %+v", done)
			}
			if !done.Delivery.Pushed {
				t.Fatalf("partial/undetermined 必须回投，不能被当成失败静默丢弃: %+v", done.Delivery)
			}
			select {
			case got := <-delivered:
				if got.Status != status {
					t.Fatalf("回投状态 = %s", got.Status)
				}
			case <-time.After(time.Second):
				t.Fatal("deliverer 没有收到任务")
			}
			stats := m.Stats()
			if stats.Completed != 0 {
				t.Fatalf("partial/undetermined 不应计入 completed: %+v", stats)
			}
			if status == StatusPartial && stats.Partial != 1 {
				t.Fatalf("partial 计数 = %d", stats.Partial)
			}
			if status == StatusUndetermined && stats.Undetermined != 1 {
				t.Fatalf("undetermined 计数 = %d", stats.Undetermined)
			}
		})
	}
}
