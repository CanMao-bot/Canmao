package memfile

import (
	"strings"
	"testing"
)

func TestTokenizeChineseUnigramAndBigram(t *testing.T) {
	tokens := Tokenize("记忆层")
	set := map[string]bool{}
	for _, tok := range tokens {
		set[tok] = true
	}
	for _, want := range []string{"记", "忆", "层", "记忆", "忆层"} {
		if !set[want] {
			t.Fatalf("token %q missing from %v", want, tokens)
		}
	}
}

func TestTokenizeEnglishAndMixed(t *testing.T) {
	tokens := Tokenize("Python3 并发")
	set := map[string]bool{}
	for _, tok := range tokens {
		set[tok] = true
	}
	for _, want := range []string{"python3", "python", "3", "并发", "并", "发"} {
		if !set[want] {
			t.Fatalf("token %q missing from %v", want, tokens)
		}
	}
	if set["Python3"] {
		t.Fatal("tokens must be lowercased")
	}
}

func TestChunkDocumentLineRanges(t *testing.T) {
	raw := "---\nstatus: active\n---\n# A\n\nalpha\n\n## B\nbeta\n"
	chunks := ChunkDocument("note.md", raw)
	if len(chunks) != 2 {
		t.Fatalf("chunks = %#v", chunks)
	}
	if chunks[0].Heading != "A" || chunks[0].StartLine != 4 || chunks[0].EndLine != 6 {
		t.Fatalf("first chunk = %#v", chunks[0])
	}
	if chunks[1].Heading != "B" || chunks[1].StartLine != 8 || chunks[1].EndLine != 9 {
		t.Fatalf("second chunk = %#v", chunks[1])
	}
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	if got := strings.Join(lines[chunks[1].StartLine-1:chunks[1].EndLine], "\n"); got != chunks[1].Text {
		t.Fatalf("line range mismatch: %q vs %q", got, chunks[1].Text)
	}
}

func TestChunkDocumentIgnoresHeadingsInCodeFence(t *testing.T) {
	raw := "# 标题\n\n```bash\n# 这是注释不是标题\n```\n\n正文\n"
	chunks := ChunkDocument("note.md", raw)
	if len(chunks) != 1 {
		t.Fatalf("code fence created extra chunk: %#v", chunks)
	}
	if !strings.Contains(chunks[0].Text, "# 这是注释不是标题") {
		t.Fatalf("code fence content lost: %#v", chunks[0])
	}
}
