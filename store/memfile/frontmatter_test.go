package memfile

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func newTestFS(t *testing.T) *FS {
	t.Helper()
	f, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFrontmatterRoundTrip(t *testing.T) {
	f := newTestFS(t)
	want := Frontmatter{
		Name:         "咖啡偏好",
		Description:  "主人的咖啡口味与限制",
		Tags:         []string{"personal", "饮食"},
		Project:      "canmao",
		Importance:   4,
		Status:       StatusActive,
		CreatedAt:    "2026-12-08T08:00:00Z",
		UpdatedAt:    "2026-12-08T09:30:00Z",
		SupersededBy: "",
	}
	body := "# 咖啡偏好\n\n喜欢无糖拿铁，乳糖不耐受。\n\n## 细节\n\n每天不超过两杯。"
	if err := f.Write(context.Background(), &Note{Path: "digest/personal/coffee.md", Frontmatter: want, Body: body}); err != nil {
		t.Fatal(err)
	}
	doc, err := f.Read(context.Background(), "digest/personal/coffee.md")
	if err != nil {
		t.Fatal(err)
	}
	if !doc.HasFrontmatter {
		t.Fatal("frontmatter missing after round trip")
	}
	if !reflect.DeepEqual(doc.Frontmatter, want) {
		t.Fatalf("frontmatter mismatch:\n got %#v\nwant %#v", doc.Frontmatter, want)
	}
	if doc.Body != body {
		t.Fatalf("body mismatch:\n got %q\nwant %q", doc.Body, body)
	}
	if doc.BodyStartLine != 13 {
		t.Fatalf("body start line = %d, want 13", doc.BodyStartLine)
	}
	if !strings.HasPrefix(doc.Raw, "---\n") || !strings.Contains(doc.Raw, "status: active") {
		t.Fatalf("rendered file not human readable:\n%s", doc.Raw)
	}
}

func TestFrontmatterExtraKeysSurviveRoundTrip(t *testing.T) {
	f := newTestFS(t)
	raw := "---\nname: 旧笔记\nowner_note: 手工字段\nstatus: active\n---\n正文\n"
	if err := f.atomicWrite("MEMORY.md", []byte(raw)); err != nil {
		t.Fatal(err)
	}
	doc, err := f.Read(context.Background(), "MEMORY.md")
	if err != nil {
		t.Fatal(err)
	}
	if doc.Frontmatter.Extra["owner_note"] != "手工字段" {
		t.Fatalf("extra keys lost: %#v", doc.Frontmatter.Extra)
	}
}

func TestCorruptFrontmatterDegradesToBody(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"坏 YAML", "---\nname: [oops\n---\n正文第一行\n第二行"},
		{"没有闭合分隔符", "---\nname: 半截\n正文"},
		{"没有 frontmatter", "# 纯正文\n\n[[链接]]"},
		{"空文件", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := ParseDocument("note.md", tc.raw)
			want := strings.TrimRight(strings.ReplaceAll(tc.raw, "\r\n", "\n"), "\n")
			if doc.Body != want {
				t.Fatalf("body = %q, want whole text %q", doc.Body, want)
			}
			if doc.BodyStartLine != 1 {
				t.Fatalf("body start = %d, want 1", doc.BodyStartLine)
			}
			if doc.HasFrontmatter {
				t.Fatal("corrupt frontmatter should not be reported as parsed")
			}
			if doc.Frontmatter.EffectiveStatus() != StatusActive {
				t.Fatalf("degraded note status = %q, want active", doc.Frontmatter.EffectiveStatus())
			}
		})
	}
}

func TestUnknownStatusStaysVisibleAndWriteRejects(t *testing.T) {
	doc := ParseDocument("x.md", "---\nstatus: strange\n---\n正文")
	if doc.Frontmatter.EffectiveStatus() != StatusActive {
		t.Fatalf("unknown status hid the note: %q", doc.Frontmatter.EffectiveStatus())
	}
	f := newTestFS(t)
	err := f.Write(context.Background(), &Note{Path: "x.md", Frontmatter: Frontmatter{Status: "strange"}})
	if err == nil {
		t.Fatal("Write accepted unknown status")
	}
}

func TestCRLFIsNormalized(t *testing.T) {
	doc := ParseDocument("x.md", "---\r\nstatus: superseded\r\n---\r\n第一行\r\n第二行\r\n")
	if !doc.HasFrontmatter || doc.Frontmatter.Status != StatusSuperseded {
		t.Fatalf("CRLF frontmatter not parsed: %#v", doc.Frontmatter)
	}
	if doc.Body != "第一行\n第二行" {
		t.Fatalf("body = %q", doc.Body)
	}
}
