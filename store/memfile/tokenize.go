package memfile

import (
	"strings"
	"unicode"
)

// Tokenize 是 BM25 使用的分词策略，故意保持“无词典、无外部服务”：
//
//   - 汉字连续片段：同时输出单字与相邻双字（bigram）。
//   - 拉丁字母/数字：小写整词；字母数字混合时再拆出字母段与数字段。
//
// 选单字 + 双字的理由：中文没有空格，纯双字索引遇到“记忆层”查“记忆”能中，
// 但遇到单字查询或未登录词（人名、缩写）会漏；纯单字又太吵。两者都进倒排，
// 由 BM25 的 IDF 自动压低“的/了”这类高频单字，常用查询就能稳定命中，
// 同时不需要维护词典或调用分词服务。
func Tokenize(text string) []string {
	var out []string
	var han []rune
	var word []rune
	flushHan := func() {
		if len(han) == 0 {
			return
		}
		for i, r := range han {
			out = append(out, string(r))
			if i > 0 {
				out = append(out, string(han[i-1:i+1]))
			}
		}
		han = han[:0]
	}
	flushWord := func() {
		if len(word) == 0 {
			return
		}
		tok := strings.ToLower(string(word))
		word = word[:0]
		if len([]rune(tok)) >= 2 || allDigits(tok) {
			out = append(out, tok)
		}
		// python3 → 额外给 python / 3，避免英文版本号把词切断。
		letters, digits := splitAlphaDigits(tok)
		if letters != "" && digits != "" {
			if len([]rune(letters)) >= 2 {
				out = append(out, letters)
			}
			if len([]rune(digits)) >= 2 || allDigits(digits) {
				out = append(out, digits)
			}
		}
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word = append(word, r)
		default:
			flushHan()
			flushWord()
		}
	}
	flushHan()
	flushWord()
	return out
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func splitAlphaDigits(s string) (letters, digits string) {
	var l, d strings.Builder
	for _, r := range s {
		if unicode.IsDigit(r) {
			d.WriteRune(r)
		} else {
			l.WriteRune(r)
		}
	}
	return l.String(), d.String()
}

// QueryTerms 是“贴到查询上”的分词策略：在 Tokenize 的结果里，
// 只要有双字或拉丁词，就丢掉同一段汉字里的单字。
//
// 依据：索引端同时存单字与双字是为了召回（查“记忆”能命中“记忆层”附近的词），
// 但查询端的单字会和双字重复计数同一处证据 —— 查询“记忆层 文件 设计优先级”
// 会变成 17 个词项，其中 9 个是“文/件/设/计”这类到处都有的单字，它们的 IDF
// 之和足以让一段只是“字都出现过”的无关长文盖过真正讨论该主题的短笔记。
// 双字已经能精确表达“相邻”这一语义，单字只在查不到任何双字/拉丁词时兜底。
func QueryTerms(text string) []string {
	tokens := Tokenize(text)
	hasStrong := false
	for _, t := range tokens {
		if !isSingleHan(t) {
			hasStrong = true
			break
		}
	}
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if hasStrong && isSingleHan(t) {
			continue
		}
		out = append(out, t)
	}
	return uniqueTokens(out)
}

func isSingleHan(tok string) bool {
	r := []rune(tok)
	return len(r) == 1 && unicode.Is(unicode.Han, r[0])
}

// uniqueTokens 去重，避免查询里重复的词把 BM25 分数叠加放大。
func uniqueTokens(tokens []string) []string {
	seen := make(map[string]bool, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}
