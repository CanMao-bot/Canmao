package memfile

import (
	"context"
	"testing"
)

func TestParseLinksVariants(t *testing.T) {
	text := "看 [[daily/2026-12-08/topic-a.md|主题 A]] 和 [[topic-b]]，还有 [[digest/personal/x.md#小节]]。\n" +
		"行内代码 `[[not-a-link]]` 不算。\n" +
		"```\n[[fenced]]\n```\n" +
		"末尾 [[  带空格  |  别名  ]]\n"
	links := ParseLinks(text)
	type want struct{ target, alias string }
	got := make([]want, 0, len(links))
	for _, l := range links {
		got = append(got, want{l.Target, l.Alias})
	}
	expected := []want{
		{"daily/2026-12-08/topic-a.md", "主题 A"},
		{"topic-b", ""},
		{"digest/personal/x.md", ""},
		{"带空格", "别名"},
	}
	if len(got) != len(expected) {
		t.Fatalf("links = %#v, want %#v", got, expected)
	}
	for i := range expected {
		if got[i] != expected[i] {
			t.Fatalf("link %d = %#v, want %#v", i, got[i], expected[i])
		}
	}
}

func TestGraphBidirectionalLinks(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	day := "daily/2026-12-08.md"
	topicA := "daily/2026-12-08/topic-a.md"
	topicB := "daily/2026-12-08/topic-b.md"
	files := map[string]string{
		day:                          "- [[daily/2026-12-08/topic-a.md|主题 A]]\n- [[2026-12-08/topic-b]]\n",
		topicA:                       "# A\n\n引用 [[digest/personal/profile.md]]\n",
		topicB:                       "# B\n\n回到 [[topic-a.md#细节]]\n",
		"digest/personal/profile.md": "# 画像\n\n被 A 引用。\n",
	}
	for p, body := range files {
		if err := f.Write(ctx, &Note{Path: p, Body: body}); err != nil {
			t.Fatal(err)
		}
	}
	links, err := f.Links(ctx, day)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 2 || links[0].Alias != "主题 A" && links[1].Alias != "主题 A" {
		t.Fatalf("outgoing links = %#v", links)
	}
	back, err := f.Backlinks(ctx, topicA)
	if err != nil {
		t.Fatal(err)
	}
	if len(back) != 2 {
		t.Fatalf("backlinks = %#v, want 2", back)
	}
	if back[0].From != day || back[1].From != topicB {
		t.Fatalf("backlink order = %#v", back)
	}
	var alias string
	for _, b := range back {
		if b.From == day {
			alias = b.Alias
		}
	}
	if alias != "主题 A" {
		t.Fatalf("alias lost in backlink: %q", alias)
	}
	profileBack, err := f.Backlinks(ctx, "digest/personal/profile.md")
	if err != nil || len(profileBack) != 1 || profileBack[0].From != topicA {
		t.Fatalf("nested dir backlinks = %#v, %v", profileBack, err)
	}
}

func TestLinksToMissingFileStayVisible(t *testing.T) {
	f := newTestFS(t)
	ctx := context.Background()
	if err := f.Write(ctx, &Note{Path: "daily/2026-12-08.md", Body: "[[还没有写的笔记]]"}); err != nil {
		t.Fatal(err)
	}
	links, err := f.Links(ctx, "daily/2026-12-08.md")
	if err != nil || len(links) != 1 || links[0].Target != "还没有写的笔记" {
		t.Fatalf("dangling link lost: %#v, %v", links, err)
	}
}
