package memfile

import (
	"regexp"
	"strings"
)

// Chunk 是一段可检索的正文切块，行号是文件中的物理行号（1-based）。
type Chunk struct {
	Path      string
	StartLine int
	EndLine   int
	Heading   string
	Text      string
}

var headingPattern = regexp.MustCompile(`^(#{1,6})[ \t]+(.+?)[ \t]*#*[ \t]*$`)

// ChunkDocument 按 markdown 标题切块：每个标题到下一个标题之间是一块，
// 标题前的引言单独成块。代码块内的 # 不当作标题。
func ChunkDocument(rel, raw string) []Chunk {
	doc := ParseDocument(rel, raw)
	if strings.TrimSpace(doc.Body) == "" {
		return nil
	}
	lines := strings.Split(doc.Body, "\n")
	var chunks []Chunk
	startLine := doc.BodyStartLine
	heading := ""
	var buf []string
	inFence := false
	fenceMark := ""

	flush := func(endLine int) {
		// 去掉尾部空行，行号区间只覆盖有内容的行。
		for len(buf) > 0 && strings.TrimSpace(buf[len(buf)-1]) == "" {
			buf = buf[:len(buf)-1]
			endLine--
		}
		// 去掉引言/段落前的空行，并同步起始行号。
		for len(buf) > 0 && strings.TrimSpace(buf[0]) == "" {
			buf = buf[1:]
			startLine++
		}
		text := strings.TrimSpace(strings.Join(buf, "\n"))
		if text == "" {
			buf = nil
			return
		}
		chunks = append(chunks, Chunk{Path: rel, StartLine: startLine, EndLine: endLine, Heading: heading, Text: text})
		buf = nil
	}

	for i, line := range lines {
		lineNo := doc.BodyStartLine + i
		trimmed := strings.TrimSpace(line)
		if inFence {
			if strings.HasPrefix(trimmed, fenceMark) {
				inFence = false
			}
			buf = append(buf, line)
			continue
		}
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = true
			fenceMark = trimmed[:3]
			buf = append(buf, line)
			continue
		}
		if m := headingPattern.FindStringSubmatch(line); m != nil {
			flush(lineNo - 1)
			heading = strings.TrimSpace(m[2])
			startLine = lineNo
			buf = append(buf, line)
			continue
		}
		buf = append(buf, line)
	}
	flush(doc.BodyStartLine + len(lines) - 1)
	return chunks
}
