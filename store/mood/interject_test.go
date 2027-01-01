package mood

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInterjectionStateRoundTripAndAtomicReplacement(t *testing.T) {
	dir := t.TempDir()
	store, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.LoadInterjections()
	if err != nil || len(state) != 0 {
		t.Fatalf("new state: %v, %v", state, err)
	}
	at := time.Now().UTC().Truncate(time.Millisecond)
	state["10"] = InterjectionState{NextChat: at.Add(time.Minute), NextCare: at, Sent: []time.Time{at}, LastReply: "example"}
	if err = store.SaveInterjections(state); err != nil {
		t.Fatal(err)
	}
	state["10"] = InterjectionState{NextChat: at.Add(time.Hour)}
	if err = store.SaveInterjections(state); err != nil {
		t.Fatal(err)
	}
	reopened, _ := New(dir)
	restored, err := reopened.LoadInterjections()
	if err != nil || !restored["10"].NextChat.Equal(at.Add(time.Hour)) {
		t.Fatalf("restored=%v err=%v", restored, err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, ".interjections-*"))
	if len(files) != 0 {
		t.Fatal("temporary files leaked")
	}
	if err = os.WriteFile(filepath.Join(dir, "interjections.json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = reopened.LoadInterjections(); err == nil {
		t.Fatal("corruption treated as empty quota")
	}
}
