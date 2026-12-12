package ai

import (
	"context"
	"strings"
	"testing"

	"gobot/store/modelwin"
)

func TestModelContextCommandSetsPersistentOverride(t *testing.T) {
	s := securityFixture(t)
	dir := t.TempDir()
	store, err := modelwin.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.models.SetWindowStore(store)
	ev := securityEvent("1", "", "/model ctx qwen3.8-flash 1000000")
	if handled, done := s.handleCommands(context.Background(), s.bot, ev, true); !handled || !done {
		t.Fatal("/model ctx 未被处理")
	}
	if out := nextReply(t, s); !strings.Contains(out, "手动设置上下文 1000000") {
		t.Fatalf("reply = %s", out)
	}
	if win, src := s.models.ResolveWindow("", "qwen3.8-flash"); win != 1000000 || src != WindowSourceManual {
		t.Fatalf("ResolveWindow = %d/%s", win, src)
	}
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if loaded["qwen3.8-flash"] != 1000000 {
		t.Fatalf("未持久化: %+v", loaded)
	}
}
