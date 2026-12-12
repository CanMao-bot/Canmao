package sched

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func TestLegacyTasksGetMessageKindAndAgentColumns(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "sched.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE tasks (
		id INTEGER PRIMARY KEY AUTOINCREMENT, type TEXT NOT NULL, content TEXT NOT NULL,
		scope TEXT NOT NULL, group_id TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL DEFAULT '',
		target_at INTEGER DEFAULT 0, interval INTEGER DEFAULT 0, enabled INTEGER DEFAULT 1,
		run_count INTEGER DEFAULT 0, created_at INTEGER DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tasks(type,content,scope,group_id,user_id,target_at,enabled,created_at)
		VALUES('once','legacy','private','','u1',?,1,?)`, time.Now().Unix()-10, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	list, err := st.List("private", "", "u1")
	if err != nil || len(list) != 1 {
		t.Fatalf("legacy list=%+v err=%v", list, err)
	}
	if list[0].Kind != "message" {
		t.Fatalf("旧任务 kind=%q, want message", list[0].Kind)
	}
	id, err := st.Add(&Task{
		Type: "once", Kind: "agent", Content: "report", Scope: "group", GroupID: "G",
		SessionID: 7, ActorID: "owner", Prompt: "subagent", Model: "m", WorkDir: "w",
		TaskMode: "normal", AgentMode: "general", Announce: true, TimeoutSec: 600,
		TargetAt: time.Now().Unix() + 60, Enabled: true, CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	list, err = st.List("group", "G", "")
	if err != nil || len(list) != 1 || list[0].ID != id {
		t.Fatalf("agent list=%+v err=%v", list, err)
	}
	got := list[0]
	if got.Kind != "agent" || got.SessionID != 7 || got.ActorID != "owner" || !got.Announce ||
		got.Prompt != "subagent" || got.Model != "m" || got.WorkDir != "w" ||
		got.TaskMode != "normal" || got.AgentMode != "general" || got.TimeoutSec != 600 {
		t.Fatalf("agent 字段未完整往返: %+v", got)
	}
}
