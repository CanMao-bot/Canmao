package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gobot/core"
)

func workspaceContext(uid, gid string) context.Context {
	ev := &core.Event{UserID: uid, DetailType: "private"}
	if gid != "" {
		ev.DetailType = "group"
		ev.GroupID = gid
	}
	return core.WithEvent(context.Background(), ev)
}

func TestWorkspaceGroupSharingIsolationAndPersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.Directory(workspaceContext("3", "10"))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		uid, gid string
		same     bool
	}{{"4", "10", true}, {"3", "11", false}, {"3", "", false}, {"4", "", false}} {
		path, err := st.Directory(workspaceContext(test.uid, test.gid))
		if err != nil {
			t.Fatal(err)
		}
		if (path == first) != test.same {
			t.Fatal("incorrect workspace isolation", test)
		}
	}
	if _, err := st.Open(context.Background()); err == nil {
		t.Fatal("missing identity accepted")
	}
	if err := os.WriteFile(filepath.Join(first, "kept.txt"), []byte("persistent"), 0600); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	path, err := st.ResolveFile(workspaceContext("4", "10"), "kept.txt")
	if err != nil || filepath.Dir(path) != first {
		t.Fatal(path, err)
	}
}

func TestWorkspaceRejectsTraversalAndExternalSymlinks(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	h, err := st.Open(workspaceContext("3", "10"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, name := range []string{"../group_11/private.txt", `..\group_11\private.txt`, "/etc/passwd", `C:\private.txt`, "test.txt:stream"} {
		if _, err := h.Relative(name); err == nil {
			t.Fatal("accepted unsafe path", name)
		}
	}
	outside := filepath.Join(t.TempDir(), "private.txt")
	os.WriteFile(outside, []byte("outside"), 0600)
	if err := os.Symlink(outside, filepath.Join(h.Dir, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := st.ResolveFile(workspaceContext("3", "10"), "link"); err == nil {
		t.Fatal("escaped workspace through symlink")
	}
	if _, err := st.SaveAttachment("../outside", "name", nil); err == nil {
		t.Fatal("invalid source accepted")
	}
}

func TestAttachmentsAreDurableAndNeverOverwrite(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	path, err := st.SaveAttachment("group_10", "a.txt", []byte("original"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SaveAttachment("group_10", "a.txt", []byte("replacement")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "original" || !strings.Contains(path, "attachments") {
		t.Fatal(string(data))
	}
}
