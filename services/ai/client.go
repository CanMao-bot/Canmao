package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"gobot/core"
)

type ToolParam struct {
	Type        string                 `json:"type"`
	Description string                 `json:"description,omitempty"`
	Enum        []string               `json:"enum,omitempty"`
	Items       map[string]interface{} `json:"items,omitempty"`
}

type ToolParameters struct {
	Type       string                `json:"type"`
	Properties map[string]*ToolParam `json:"properties,omitempty"`
	Required   []string              `json:"required,omitempty"`
	Raw        json.RawMessage       `json:"-"` // MCP 等外部工具保留完整 Schema。
}

func (p ToolParameters) MarshalJSON() ([]byte, error) {
	if len(p.Raw) > 0 {
		return p.Raw, nil
	}
	type plain ToolParameters
	return json.Marshal(plain(p))
}

type Tool struct {
	Type      string                                                                 `json:"type"`
	Function  ToolFunction                                                           `json:"function"`
	Risk      RiskLevel                                                              `json:"-"`
	Authorize func(context.Context, map[string]interface{}) error                    `json:"-"`
	Timeout   time.Duration                                                          `json:"-"`
	Callback  func(ctx context.Context, args map[string]interface{}) (string, error) `json:"-"`
}

type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  ToolParameters `json:"parameters"`
}

// NewTool 创建标准 function 类型工具, params 为属性名->属性定义, required 为必填参数
// 默认风险为中风险(需发起人确认); 需覆盖请设置 Tool.Risk
func NewTool(name, desc string, params map[string]*ToolParam, required []string, cb func(ctx context.Context, args map[string]interface{}) (string, error)) Tool {
	return Tool{
		Type: "function",
		Function: ToolFunction{
			Name:        name,
			Description: desc,
			Parameters: ToolParameters{
				Type:       "object",
				Properties: params,
				Required:   required,
			},
		},
		Risk:     RiskMedium,
		Callback: cb,
	}
}

type Message struct {
	Role             string      `json:"role"`
	Content          interface{} `json:"content,omitempty"`
	ReasoningContent string      `json:"reasoning_content,omitempty"` // 仅在模型续答中回传，不展示或保存到聊天正文
	ToolCallID       string      `json:"tool_call_id,omitempty"`
	ToolCalls        []ToolCall  `json:"tool_calls,omitempty"`
}

// ContentPart 多模态消息内容片段
type ContentPart struct {
	Type     string        `json:"type"` // text / image_url
	Text     string        `json:"text,omitempty"`
	ImageURL *ImageURLPart `json:"image_url,omitempty"`
}

type ImageURLPart struct {
	URL string `json:"url"`
}

// NewTextMessage 纯文本消息
func NewTextMessage(role, content string) Message {
	return Message{Role: role, Content: content}
}

// NewMultimodalMessage 含图片的多模态消息
func NewMultimodalMessage(role, text string, imageURLs []string) Message {
	parts := make([]ContentPart, 0, len(imageURLs)+1)
	if text != "" {
		parts = append(parts, ContentPart{Type: "text", Text: text})
	}
	for _, u := range imageURLs {
		parts = append(parts, ContentPart{Type: "image_url", ImageURL: &ImageURLPart{URL: u}})
	}
	return Message{Role: role, Content: parts}
}

// TextContent 提取消息的文本内容(用于会话历史)
func (m Message) TextContent() string {
	switch c := m.Content.(type) {
	case string:
		return c
	case []ContentPart:
		var b strings.Builder
		for _, p := range c {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	case []interface{}:
		// interface{} content decoded from a compatible API becomes JSON objects.
		var b strings.Builder
		for _, part := range c {
			if p, ok := part.(map[string]interface{}); ok && p["type"] == "text" {
				if text, ok := p["text"].(string); ok {
					b.WriteString(text)
				}
			}
		}
		return b.String()
	}
	return ""
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type thinkingMode struct {
	Type string `json:"type"`
}

// EndpointSource 提供当前连接参数(由 ModelRegistry 实现)
type EndpointSource interface {
	Endpoint() (baseURL, apiKey, model string, err error)
}

// EndpointSourceEx 扩展: 额外提供代理
type EndpointSourceEx interface {
	EndpointEx() (baseURL, apiKey, model, proxy string, err error)
}

type Client struct {
	cfg          *core.AIConfig
	source       EndpointSource
	http         *http.Client
	clientMu     sync.Mutex
	proxyClients map[string]*http.Client
	usage        *usageRecorder
	usageScope   func(context.Context) (int64, string)
}

func NewClient(cfg *core.AIConfig) *Client {
	return &Client{
		cfg:  cfg,
		http: httpClientFor("", time.Duration(cfg.Timeout)*time.Second),
	}
}

// SetEndpointSource 设置动态端点源(模型注册表)
func (c *Client) SetEndpointSource(s EndpointSource) { c.source = s }

// endpoint 返回当前请求的 baseURL/apiKey/model/proxy
func (c *Client) endpoint() (string, string, string, string) {
	if ex, ok := c.source.(EndpointSourceEx); ok {
		if base, key, model, proxy, err := ex.EndpointEx(); err == nil && base != "" {
			return base, key, model, proxy
		}
	}
	if c.source != nil {
		if base, key, model, err := c.source.Endpoint(); err == nil && base != "" {
			return base, key, model, ""
		}
	}
	return c.cfg.BaseURL, c.cfg.APIKey, c.cfg.Model, ""
}

type ctxModelKey struct{}

type requestEndpoint struct {
	BaseURL, APIKey, Model, Proxy string
	Window                        int
	Provider                      string
}
type endpointKey struct{}

func (c *Client) pin(ctx context.Context, window int) context.Context {
	endpoint := c.usageEndpoint(window)
	if over := modelFromCtx(ctx); over != "" {
		endpoint.Model = over
	}
	return context.WithValue(ctx, endpointKey{}, endpoint)
}

func (c *Client) usageEndpoint(window int) requestEndpoint {
	if r, ok := c.source.(*ModelRegistry); ok {
		if p, err := r.CurrentProvider(); err == nil {
			return requestEndpoint{p.BaseURL, p.APIKey, p.Model, p.Proxy, window, p.Name}
		}
	}
	base, key, model, proxy := c.endpoint()
	return requestEndpoint{base, key, model, proxy, window, "config"}
}

// WithModelOverride 在 context 中指定本次请求使用的模型(按用户组)
func WithModelOverride(ctx context.Context, model string) context.Context {
	return context.WithValue(ctx, ctxModelKey{}, model)
}

func modelFromCtx(ctx context.Context) string {
	if m, ok := ctx.Value(ctxModelKey{}).(string); ok {
		return m
	}
	return ""
}

type ctxReasoningKey struct{}
type ctxNoThinkingKey struct{}
type ctxThinkingKey struct{}

// WithReasoningEffort 覆盖本次请求的 reasoning_effort；空串表示明确不发送该
// 字段（后台任务不应该继承主对话的高推理档）。
func WithReasoningEffort(ctx context.Context, effort string) context.Context {
	return context.WithValue(ctx, ctxReasoningKey{}, effort)
}

// WithoutThinking 显式关闭 thinking，供后台蒸馏等低成本请求使用。
func WithoutThinking(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxNoThinkingKey{}, true)
}

// WithThinkingEnabled 显式开启 thinking。子代理 thinking=on 使用：
// 与“继承”不同，它明确要求本次请求带上 enabled。
func WithThinkingEnabled(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxThinkingKey{}, true)
}

func thinkingEnabledFromCtx(ctx context.Context) bool {
	v, _ := ctx.Value(ctxThinkingKey{}).(bool)
	return v
}

func reasoningEffortFromCtx(ctx context.Context, fallback string) string {
	if v, ok := ctx.Value(ctxReasoningKey{}).(string); ok {
		return v
	}
	return fallback
}

func thinkingDisabledFromCtx(ctx context.Context) bool {
	v, _ := ctx.Value(ctxNoThinkingKey{}).(bool)
	return v
}

// Complete 返回模型完整回复消息(可能含 ToolCalls)
func (c *Client) Complete(ctx context.Context, messages []Message, tools []Tool) (_ *Message, resultErr error) {
	// Retries share the original request deadline instead of doubling the timeout.
	if c.cfg.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(c.cfg.Timeout)*time.Second)
		defer cancel()
	}
	selected := c.usageEndpoint(0)
	if endpoint, ok := ctx.Value(endpointKey{}).(requestEndpoint); ok {
		selected = endpoint
	}
	baseURL, apiKey, model, proxy := selected.BaseURL, selected.APIKey, selected.Model, selected.Proxy
	if m := modelFromCtx(ctx); m != "" {
		model = m
	}
	event := usageEvent(ctx, c, selected.Provider, model)
	attempted := false
	defer func() {
		if !attempted {
			return
		}
		event.Failed, event.ErrorClass = resultErr != nil, usageErrorClass(resultErr)
		c.usage.submit(event)
	}()
	ctx = context.WithValue(ctx, usageRetryKey{}, func(err error) {
		if err == nil {
			attempted = true
			return
		}
		retry := event
		retry.Failed, retry.ErrorClass = true, usageErrorClass(err)
		c.usage.submit(retry)
		attempted = false
	})
	req := struct {
		Model           string        `json:"model"`
		ReasoningEffort string        `json:"reasoning_effort,omitempty"`
		Thinking        *thinkingMode `json:"thinking,omitempty"`
		Messages        []Message     `json:"messages"`
		Tools           []Tool        `json:"tools"`
		MaxTokens       int           `json:"max_tokens"`
		Temperature     float64       `json:"temperature"`
		Stream          bool          `json:"stream"`
	}{
		Model:           model,
		ReasoningEffort: reasoningEffortFromCtx(ctx, c.cfg.ReasoningEffort),
		Messages:        messages,
		Tools:           tools,
		MaxTokens:       c.cfg.MaxTokens,
		Temperature:     c.cfg.Temperature,
		Stream:          false,
	}
	thinking := c.cfg.ThinkingEnabled
	if thinkingEnabledFromCtx(ctx) {
		enabled := true
		thinking = &enabled
	}
	if thinkingDisabledFromCtx(ctx) {
		disabled := false
		thinking = &disabled
	}
	if thinking != nil {
		mode := "disabled"
		if *thinking {
			mode = "enabled"
		}
		req.Thinking = &thinkingMode{Type: mode}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	client := c.clientForProxy(proxy)
	respBody, err := requestModel(ctx, client, baseURL+"/chat/completions", apiKey, body)
	if err != nil {
		return nil, err
	}

	var result struct {
		Usage   json.RawMessage `json:"usage"`
		Choices []struct {
			Message Message `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("解析 LLM 响应: %w", err)
	}
	event.ModelTokens = normalizeUsage(result.Usage)
	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("LLM 无响应")
	}
	msg := result.Choices[0].Message
	// Normalize final text at the model boundary so replies, history, and proactive
	// messages share the same behavior. Tool names and arguments remain untouched.
	text := cleanAssistantOutput(msg.TextContent())
	msg.Content = text
	if len(msg.ToolCalls) == 0 && text == "" {
		return nil, fmt.Errorf("模型未返回可显示的正文")
	}
	return &msg, nil
}
