package adapter

import (
	"strings"
	"testing"
)

// TestQQErrorTableDocumentsNonRetryableCodes: 真机实测到的错误码必须都在表里,
// 带中文说明, 并明确标注不可重试。缺一条或把语义错误标成可重试都算回归。
func TestQQErrorTableDocumentsNonRetryableCodes(t *testing.T) {
	if len(qqErrorIndex) != len(qqErrorTable) {
		t.Fatalf("duplicate error code in table: entries=%d index=%d", len(qqErrorTable), len(qqErrorIndex))
	}
	cases := []struct {
		code    int
		message string
	}{
		{40011000, "请求数据异常"},
		{40054005, "消息被去重"},
		{11253, "内邀"},
		{40034105, "群主动消息"},
		{40093002, "当日文件容量"},
		{40093007, "富媒体文件下载失败"},
		{40034030, "content 为空"},
		{40034127, "markdown模板权限"},
	}
	for _, tc := range cases {
		info, ok := QQErrorInfoByCode(tc.code)
		if !ok {
			t.Fatalf("error code %d missing from table", tc.code)
		}
		if info.Message == "" {
			t.Fatalf("error code %d has no description", tc.code)
		}
		if !strings.Contains(info.Message, tc.message) {
			t.Fatalf("error code %d description %q does not mention %q", tc.code, info.Message, tc.message)
		}
		if info.Retryable {
			t.Fatalf("semantic error %d marked retryable", tc.code)
		}
		if APIErrorRetryable(&APIError{Code: tc.code, Message: info.Message}) {
			t.Fatalf("APIErrorRetryable(%d) = true", tc.code)
		}
	}
}
