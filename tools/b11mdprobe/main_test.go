package main

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

type recordingTransport struct {
	calls int
	body  []byte
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	if req.Body != nil {
		r.body, _ = io.ReadAll(req.Body)
	}
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(`{"id":"probe-message"}`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

func testClient(rt *recordingTransport) *http.Client {
	return &http.Client{Transport: rt}
}

func TestProbeWithoutConfirmExitsTwoAndNeverCallsNetwork(t *testing.T) {
	cases := [][]string{
		nil,
		{"-url", "http://example.invalid/messages", "-token", "secret"},
		{"-confirm"}, // 有确认但缺 url/token, 仍不应发请求
	}
	for _, args := range cases {
		rt := &recordingTransport{}
		var stdout, stderr bytes.Buffer
		code := run(args, func(string) string { return "" }, testClient(rt), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("args=%v 退出码 = %d, want 2", args, code)
		}
		if rt.calls != 0 {
			t.Fatalf("args=%v 缺少确认/参数时仍发起了 %d 次网络请求", args, rt.calls)
		}
		if !strings.Contains(stderr.String(), "未发起任何网络请求") {
			t.Fatalf("args=%v 缺少零网络说明: %q", args, stderr.String())
		}
	}
}

func TestProbeConfirmedSendsMarkdownProbe(t *testing.T) {
	rt := &recordingTransport{}
	var stdout, stderr bytes.Buffer
	code := run([]string{"-confirm", "-url", "http://example.invalid/messages", "-token", "secret"},
		func(string) string { return "" }, testClient(rt), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("确认后应发送并成功, code=%d stderr=%s", code, stderr.String())
	}
	if rt.calls != 1 {
		t.Fatalf("确认后应只发 1 次请求, got %d", rt.calls)
	}
	body := string(rt.body)
	for _, want := range []string{`"msg_type":2`, "| 列 A |", "```go", "~~这一行应该显示删除线~~", "1. 第一项"} {
		if !strings.Contains(body, want) {
			t.Fatalf("探测正文缺少 %q:\n%s", want, body)
		}
	}
	if !strings.Contains(stdout.String(), "不判断表格/围栏代码块/删除线/有序列表是否渲染") {
		t.Fatalf("输出缺少“不判断渲染结果”的提醒: %q", stdout.String())
	}
}

func TestProbeUsesEnvTokenAndPassiveSequence(t *testing.T) {
	rt := &recordingTransport{}
	var stdout, stderr bytes.Buffer
	code := run([]string{"-confirm", "-url", "http://example.invalid/messages", "-msg-id", "MSG1", "-msg-seq", "7"},
		func(key string) string {
			if key == "QQ_BOT_TOKEN" {
				return "from-env"
			}
			return ""
		}, testClient(rt), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("环境变量 token + 被动回复应成功, code=%d stderr=%s", code, stderr.String())
	}
	body := string(rt.body)
	if !strings.Contains(body, `"msg_id":"MSG1"`) || !strings.Contains(body, `"msg_seq":7`) {
		t.Fatalf("被动回复字段没有透传:\n%s", body)
	}
}
