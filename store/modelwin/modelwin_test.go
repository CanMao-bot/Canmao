package modelwin

import (
	"os"
	"testing"
)

func writeBad(path string) error { return os.WriteFile(path, []byte("{"), 0600) }

func TestLoadSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := st.Load()
	if err != nil || len(loaded) != 0 {
		t.Fatalf("初始 = %+v, %v", loaded, err)
	}
	if err := st.Save(map[string]int{"Qwen3.8-Flash": 1000000, "zero": 0}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got["qwen3.8-flash"] != 1000000 {
		t.Fatalf("键应小写归一: %+v", got)
	}
	if _, ok := got["zero"]; ok {
		t.Fatalf("非正值不应写入: %+v", got)
	}
}

func TestLoadBrokenFile(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeBad(st.path); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(); err == nil {
		t.Fatal("损坏文件应报错，由调用方降级")
	}
}
