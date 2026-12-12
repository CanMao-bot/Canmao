package session

import (
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// invalidTextMarker 追加在"转码也救不回来"的文本后面。
// B22：真机上 agent_steps.result 有 4 条不是合法 UTF-8（PowerShell 用 GBK
// 直接写进 SQLite）。宁可在记录里留一行明确标记，也不要塞一段乱码——
// 乱码既没法排查，也会让后续 JSON/日志处理出错。
const invalidTextMarker = "\n[本条内容含非法编码，已替换为占位符；原文可能有损]"

// normalizeText 把即将落库的文本统一成合法 UTF-8。
//
// 顺序：
//  1. 已经是合法 UTF-8 → 原样返回（绝大多数情况）；
//  2. 按 GB18030 解码（GBK 的超集，Windows 中文控制台默认码页）；
//  3. 仍不行 → 非法字节替换成 U+FFFD 并追加标记，绝不把乱码写进库。
func normalizeText(s string) string {
	if s == "" || utf8.ValidString(s) {
		return s
	}
	// GB18030 几乎"什么字节都能解"，所以解码成功还不够：解出来必须像人话
	// （没有替换符、没有控制字符）才采用，否则宁可留标记也不塞一段乱码。
	if decoded, err := simplifiedchinese.GB18030.NewDecoder().String(s); err == nil && looksLikeText(decoded) {
		return decoded
	}
	return strings.ToValidUTF8(s, "\uFFFD") + invalidTextMarker
}

// looksLikeText 判断解码结果是否像正常文本：不出现替换符与控制字符。
func looksLikeText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		switch r {
		case '\n', '\r', '\t':
			continue
		case utf8.RuneError:
			return false
		}
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}
