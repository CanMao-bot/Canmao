package modelsdev

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

const samplePayload = `{
  "alibaba": {"id":"alibaba","models":{
    "qwen3.8-flash":{"id":"qwen3.8-flash","tool_call":true,"reasoning":true,
      "modalities":{"input":["text","image"],"output":["text"]},
      "limit":{"context":1000000,"output":131072},
      "cost":{"input":0.15,"output":0.47,"cache_read":0.016}},
    "qwen-image-3":{"id":"qwen-image-3",
      "modalities":{"input":["text"],"output":["image"]},
      "limit":{"context":4096,"output":4096},
      "cost":{"tiers":[{"a":1}]}}
  }},
  "crossmodel": {"id":"crossmodel","models":{
    "qwen3.8-flash":{"id":"qwen3.8-flash","limit":{"context":1000000,"output":131072}}
  }},
  "liquid": {"id":"liquid","models":{
    "qwen3.8-flash":{"id":"qwen3.8-flash","limit":{"context":1048576,"output":131072}}
  }}
}`

func TestParseCatalog(t *testing.T) {
	c, err := Parse([]byte(samplePayload), "fixture", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if c.ProviderCount() != 3 || c.ModelCount() != 4 {
		t.Fatalf("providers=%d models=%d", c.ProviderCount(), c.ModelCount())
	}
	m, ok := c.Get("alibaba", "qwen3.8-flash")
	if !ok || m.Context != 1000000 || m.Output != 131072 {
		t.Fatalf("%+v %v", m, ok)
	}
	if !m.Conversational() || !m.ToolCall || !m.Reasoning {
		t.Fatalf("modalities/tool_call 解析错误: %+v", m)
	}
	if !m.Price.Known || m.Price.Input != 0.15 || m.Price.CacheRead != 0.016 {
		t.Fatalf("价格解析错误: %+v", m.Price)
	}
	img, _ := c.Get("alibaba", "qwen-image-3")
	if img.Conversational() {
		t.Fatal("output=image 应判为非对话")
	}
	if img.Price.Known {
		t.Fatalf("tiers 结构不应被当作数值价格: %+v", img.Price)
	}
	if got := c.Find("qwen3.8-flash"); len(got) != 3 {
		t.Fatalf("Find = %d", len(got))
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	c, err := Parse([]byte(samplePayload), "fixture", time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err = Save(dir, c); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ProviderCount() != c.ProviderCount() || loaded.ModelCount() != c.ModelCount() {
		t.Fatalf("round trip: %d/%d", loaded.ProviderCount(), loaded.ModelCount())
	}
	if !loaded.FetchedAt.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("FetchedAt = %s", loaded.FetchedAt)
	}
	if _, err := Load(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("缺失目录应报错")
	}
}

func TestFetchIgnoresEnvironmentProxy(t *testing.T) {
	// 本机 HTTP_PROXY/HTTPS_PROXY 曾指向已死端口；目录拉取必须直连。
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := w.Write([]byte(samplePayload)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	c, err := Fetch(context.Background(), FetchOptions{URL: server.URL, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("不应走环境代理: %v", err)
	}
	if c.ProviderCount() != 3 {
		t.Fatalf("providers = %d", c.ProviderCount())
	}
}

func TestFetchTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)
	_, err := Fetch(context.Background(), FetchOptions{URL: server.URL, Timeout: 150 * time.Millisecond})
	if err == nil {
		t.Fatal("应超时")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("错误应归为超时而不是其它失败: %v", err)
	}
}

func TestFetchBadStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	if _, err := Fetch(context.Background(), FetchOptions{URL: server.URL, Timeout: time.Second}); err == nil {
		t.Fatal("非 200 应报错")
	}
}

func TestParseRejectsEmpty(t *testing.T) {
	if _, err := Parse([]byte(`{}`), "", time.Now()); err == nil {
		t.Fatal("空载荷应报错")
	}
	if _, err := Parse([]byte(`not json`), "", time.Now()); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}
