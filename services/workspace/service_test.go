package workspace

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gobot/core"
	store "gobot/store/workspace"
)

func fixture(t *testing.T) (*Service, context.Context) {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return New(st, "", 3000), core.WithEvent(context.Background(), &core.Event{UserID: "3", GroupID: "10", DetailType: "group"})
}

func writeFixture(t *testing.T, s *Service, ctx context.Context, path, content string) {
	t.Helper()
	if result, err := s.manage(ctx, map[string]interface{}{"action": "write", "path": path, "content": content}); err != nil {
		t.Fatal(result, err)
	}
}

func TestWorkspaceFileManagementBackupTrashAndPagination(t *testing.T) {
	s, ctx := fixture(t)
	writeFixture(t, s, ctx, "notes/计划.txt", "第一行\nsecond needle\n第三行")
	if _, err := s.manage(ctx, map[string]interface{}{"action": "write", "path": "notes/计划.txt", "content": "replace"}); err == nil {
		t.Fatal("overwrote without consent")
	}
	result, err := s.manage(ctx, map[string]interface{}{"action": "write", "path": "notes/计划.txt", "content": "new content", "overwrite": true})
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]interface{}
	_ = json.Unmarshal([]byte(result), &out)
	backup := out["backup_path"].(string)
	result, err = s.read(ctx, map[string]interface{}{"path": backup, "line": float64(2), "limit": float64(6)})
	if err != nil || !strings.Contains(result, "second") || !strings.Contains(result, "next_offset") {
		t.Fatal(result, err)
	}
	for _, action := range []string{"copy", "move"} {
		result, err = s.manage(ctx, map[string]interface{}{"action": action, "path": "notes/计划.txt", "target": action + "/new.txt"})
		if err != nil {
			t.Fatal(result, err)
		}
	}
	result, err = s.manage(ctx, map[string]interface{}{"action": "delete", "path": "move"})
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(result), &out)
	result, err = s.manage(ctx, map[string]interface{}{"action": "move", "path": out["trash_path"], "target": "restored"})
	if err != nil {
		t.Fatal(result, err)
	}
	result, err = s.read(ctx, map[string]interface{}{"path": "restored/new.txt"})
	if err != nil || !strings.Contains(result, "new content") {
		t.Fatal(result, err)
	}
	result, err = s.list(ctx, map[string]interface{}{"recursive": true, "limit": float64(1)})
	if err != nil || !strings.Contains(result, "next_offset") {
		t.Fatal(result, err)
	}
	for _, path := range []string{".", "../group_11", ".trash"} {
		if _, err := s.manage(ctx, map[string]interface{}{"action": "delete", "path": path}); err == nil {
			t.Fatal("unsafe deletion", path)
		}
	}
	other := core.WithEvent(context.Background(), &core.Event{UserID: "3", GroupID: "11", DetailType: "group"})
	if _, err := s.read(other, map[string]interface{}{"path": "restored/new.txt"}); err == nil {
		t.Fatal("read other group's file")
	}
}

func TestRGLineMappingGlobOptionsAndPagination(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep required")
	}
	s, ctx := fixture(t)
	writeFixture(t, s, ctx, "a.txt", "before\nNeedle one\nneedle two")
	writeFixture(t, s, ctx, "sub/b.go", "package sample\n// NEEDLE three\n")
	writeFixture(t, s, ctx, "sub/c.txt", "--files\n")
	result, err := s.search(ctx, map[string]interface{}{"pattern": "needle", "ignore_case": true, "limit": float64(1)})
	if err != nil || !strings.Contains(result, `"line":2`) || !strings.Contains(result, `"path":"a.txt"`) || !strings.Contains(result, "next_offset") {
		t.Fatal(result, err)
	}
	result, err = s.search(ctx, map[string]interface{}{"pattern": "needle", "ignore_case": true, "glob": "**/*.go"})
	if err != nil || !strings.Contains(result, `"path":"sub/b.go"`) || strings.Contains(result, `"path":"a.txt"`) {
		t.Fatal(result, err)
	}
	result, err = s.search(ctx, map[string]interface{}{"pattern": "needle", "ignore_case": true, "offset": float64(2)})
	if err != nil || !strings.Contains(result, "NEEDLE three") {
		t.Fatal(result, err)
	}
	result, err = s.search(ctx, map[string]interface{}{"pattern": "--files", "fixed_strings": true})
	if err != nil || !strings.Contains(result, `"line":1`) || !strings.Contains(result, "sub/c.txt") {
		t.Fatal(result, err)
	}
	result, err = s.search(ctx, map[string]interface{}{"pattern": "no-match"})
	if err != nil || !strings.Contains(result, `"matches":[]`) {
		t.Fatal(result, err)
	}
	if _, err := s.search(ctx, map[string]interface{}{"pattern": "[invalid"}); err == nil {
		t.Fatal("regex error reported as no matches")
	}
	if _, err := s.search(ctx, map[string]interface{}{"pattern": "needle", "path": "../group_11"}); err == nil {
		t.Fatal("search escaped workspace")
	}
	root, _ := s.store.Directory(ctx)
	outside := filepath.Join(t.TempDir(), "private.txt")
	os.WriteFile(outside, []byte("private-search-value"), 0600)
	if err := os.Symlink(outside, filepath.Join(root, "symlink.txt")); err == nil {
		result, err = s.search(ctx, map[string]interface{}{"pattern": "private-search-value"})
		if err != nil || !strings.Contains(result, `"matches":[]`) {
			t.Fatal(result, err)
		}
	}
}
