// Package dshbridge connects Canmao to the DSH (DeepSeek Harness) host plugin
// dsh-canmao-bridge.
//
// Direction of control is one-way: Canmao -> DSH. DSH only sends completion
// callbacks (wake-ups) back to the Canmao listener started by this package.
package dshbridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"crypto/rand"
)

// Caller identifies the Canmao user behind one bridge call. Role must be
// "master" or "admin"; the DSH plugin refuses anything else.
type Caller struct {
	Actor string
	Role  string
}

// APIError is a structured error returned by the DSH bridge.
type APIError struct {
	Code    string
	Message string
	Status  int
}

func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return fmt.Sprintf("%s (%s)", e.Message, e.Code)
	}
	return e.Message
}

// Client talks to the DSH bridge over loopback HTTP.
type Client struct {
	baseURL      string
	tokenFile    string
	endpointFile string
	httpClient   *http.Client
}

// NewClient builds a bridge client. endpointFile, when present and readable,
// overrides baseURL so a drifted DSH port is discovered automatically.
func NewClient(baseURL, tokenFile, endpointFile string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	return &Client{
		baseURL:      strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		tokenFile:    tokenFile,
		endpointFile: endpointFile,
		httpClient:   &http.Client{Timeout: timeout},
	}
}

func (c *Client) base() string {
	if c.endpointFile != "" {
		if data, err := os.ReadFile(c.endpointFile); err == nil {
			var endpoint struct {
				URL string `json:"url"`
			}
			if json.Unmarshal(data, &endpoint) == nil {
				if url := strings.TrimRight(strings.TrimSpace(endpoint.URL), "/"); url != "" {
					return url
				}
			}
		}
	}
	return c.baseURL
}

func (c *Client) do(ctx context.Context, caller Caller, method, path string, body interface{}, out interface{}) error {
	token, err := readTokenFile(c.tokenFile)
	if err != nil {
		return err
	}
	base := c.base()
	if base == "" {
		return errors.New("DSH 桥接地址未配置")
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Canmao-Actor", caller.Actor)
	req.Header.Set("X-Canmao-Role", caller.Role)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("连接 DSH 桥接失败: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("读取 DSH 桥接响应失败: %w", err)
	}
	var envelope struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return fmt.Errorf("DSH 桥接返回非 JSON 响应 (HTTP %d)", resp.StatusCode)
	}
	if !envelope.OK {
		apiErr := &APIError{Status: resp.StatusCode, Message: fmt.Sprintf("DSH 桥接返回 HTTP %d", resp.StatusCode)}
		if envelope.Error != nil {
			apiErr.Code = envelope.Error.Code
			if strings.TrimSpace(envelope.Error.Message) != "" {
				apiErr.Message = envelope.Error.Message
			}
		}
		return apiErr
	}
	if out != nil && len(envelope.Data) > 0 {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return fmt.Errorf("解析 DSH 桥接响应失败: %w", err)
		}
	}
	return nil
}

// ModelSelection mirrors DSH's per-session model choice.
type ModelSelection struct {
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

// SessionInfo is the bridge's view of one DSH session.
type SessionInfo struct {
	SessionID        string          `json:"sessionId"`
	Title            string          `json:"title,omitempty"`
	Cwd              string          `json:"cwd,omitempty"`
	Running          bool            `json:"running"`
	Active           bool            `json:"active"`
	Blank            bool            `json:"blank"`
	ParentSessionID  string          `json:"parentSessionId,omitempty"`
	Origin           string          `json:"origin,omitempty"`
	UpdatedAt        int64           `json:"updatedAt,omitempty"`
	FormatStatus     string          `json:"formatStatus,omitempty"`
	Model            *ModelSelection `json:"model,omitempty"`
	TeamEnabled      *bool           `json:"teamEnabled,omitempty"`
	PermissionPreset string          `json:"permissionPreset,omitempty"`
	Watched          bool            `json:"watched,omitempty"`
	Output           string          `json:"output,omitempty"`
	Seq              *int64          `json:"seq,omitempty"`
	State            json.RawMessage `json:"state,omitempty"`
	Applied          json.RawMessage `json:"applied,omitempty"`
}

// SessionList is the list response payload.
type SessionList struct {
	Items []SessionInfo `json:"items"`
	Count int           `json:"count"`
}

// ControlRequest is the body of POST /v1/sessions/:id/control.
type ControlRequest struct {
	Provider         string  `json:"provider,omitempty"`
	Model            string  `json:"model,omitempty"`
	ReasoningEffort  *string `json:"reasoningEffort,omitempty"`
	TeamEnabled      *bool   `json:"teamEnabled,omitempty"`
	PermissionPreset string  `json:"permissionPreset,omitempty"`
	ApprovalPolicy   string  `json:"approvalPolicy,omitempty"`
	Title            string  `json:"title,omitempty"`
	Watch            *bool   `json:"watch,omitempty"`
}

// CreateRequest is the body of POST /v1/sessions.
type CreateRequest struct {
	Cwd              string  `json:"cwd,omitempty"`
	WorkspaceID      string  `json:"workspaceId,omitempty"`
	AgentPreset      string  `json:"agentPreset,omitempty"`
	Title            string  `json:"title,omitempty"`
	Provider         string  `json:"provider,omitempty"`
	Model            string  `json:"model,omitempty"`
	ReasoningEffort  *string `json:"reasoningEffort,omitempty"`
	TeamEnabled      *bool   `json:"teamEnabled,omitempty"`
	PermissionPreset string  `json:"permissionPreset,omitempty"`
	Prompt           string  `json:"prompt,omitempty"`
	Mode             string  `json:"mode,omitempty"`
	Watch            *bool   `json:"watch,omitempty"`
}

// PromptResult is the acknowledgement of POST /v1/sessions/:id/prompt.
type PromptResult struct {
	Accepted  bool     `json:"accepted"`
	SessionID string   `json:"sessionId"`
	Mode      string   `json:"mode"`
	Warnings  []string `json:"warnings,omitempty"`
}

// WaitResult is the response of POST /v1/sessions/:id/wait.
type WaitResult struct {
	SessionID string `json:"sessionId"`
	Idle      bool   `json:"idle"`
	Running   bool   `json:"running"`
	TimedOut  bool   `json:"timedOut"`
	Output    string `json:"output"`
	Seq       *int64 `json:"seq,omitempty"`
}

// ModelCatalog mirrors DSH's model catalog payload.
type ModelCatalog struct {
	Default json.RawMessage `json:"default"`
	Groups  []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Models []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Description string `json:"description,omitempty"`
			Reasoning   *struct {
				DefaultEffort string `json:"defaultEffort,omitempty"`
				Efforts       []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"efforts"`
			} `json:"reasoning,omitempty"`
		} `json:"models"`
	} `json:"groups"`
	Failures json.RawMessage `json:"failures,omitempty"`
}

// Health checks the DSH bridge.
func (c *Client) Health(ctx context.Context, caller Caller) (map[string]interface{}, error) {
	var out map[string]interface{}
	if err := c.do(ctx, caller, http.MethodGet, "/v1/health", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListSessions lists every visible DSH session.
func (c *Client) ListSessions(ctx context.Context, caller Caller) (SessionList, error) {
	var out SessionList
	if err := c.do(ctx, caller, http.MethodGet, "/v1/sessions", nil, &out); err != nil {
		return SessionList{}, err
	}
	return out, nil
}

// GetSession reads one session's detail.
func (c *Client) GetSession(ctx context.Context, caller Caller, sessionID string) (SessionInfo, error) {
	var out SessionInfo
	if err := c.do(ctx, caller, http.MethodGet, "/v1/sessions/"+escapePath(sessionID), nil, &out); err != nil {
		return SessionInfo{}, err
	}
	return out, nil
}

// CreateSession creates a session (and optionally applies control + prompt).
func (c *Client) CreateSession(ctx context.Context, caller Caller, request CreateRequest) (SessionInfo, error) {
	var out SessionInfo
	if err := c.do(ctx, caller, http.MethodPost, "/v1/sessions", request, &out); err != nil {
		return SessionInfo{}, err
	}
	return out, nil
}

// ControlSession applies model/effort/team/permission/title changes.
func (c *Client) ControlSession(ctx context.Context, caller Caller, sessionID string, request ControlRequest) (SessionInfo, error) {
	var out SessionInfo
	if err := c.do(ctx, caller, http.MethodPost, "/v1/sessions/"+escapePath(sessionID)+"/control", request, &out); err != nil {
		return SessionInfo{}, err
	}
	return out, nil
}

// PromptSession sends a prompt (queue or steer).
func (c *Client) PromptSession(ctx context.Context, caller Caller, sessionID, text, mode string) (PromptResult, error) {
	body := map[string]interface{}{"text": text}
	if mode != "" {
		body["mode"] = mode
	}
	var out PromptResult
	if err := c.do(ctx, caller, http.MethodPost, "/v1/sessions/"+escapePath(sessionID)+"/prompt", body, &out); err != nil {
		return PromptResult{}, err
	}
	return out, nil
}

// CancelSession cancels the active turn (keeps pending inbox).
func (c *Client) CancelSession(ctx context.Context, caller Caller, sessionID string) (map[string]interface{}, error) {
	var out map[string]interface{}
	if err := c.do(ctx, caller, http.MethodPost, "/v1/sessions/"+escapePath(sessionID)+"/cancel", map[string]interface{}{}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// WatchSession toggles completion wake-ups for one session.
func (c *Client) WatchSession(ctx context.Context, caller Caller, sessionID string, enabled bool) (map[string]interface{}, error) {
	var out map[string]interface{}
	if err := c.do(ctx, caller, http.MethodPost, "/v1/sessions/"+escapePath(sessionID)+"/watch", map[string]interface{}{"enabled": enabled}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// WaitSession waits for a session to become idle.
func (c *Client) WaitSession(ctx context.Context, caller Caller, sessionID string, timeoutMs int) (WaitResult, error) {
	body := map[string]interface{}{}
	if timeoutMs > 0 {
		body["timeoutMs"] = timeoutMs
	}
	var out WaitResult
	if err := c.do(ctx, caller, http.MethodPost, "/v1/sessions/"+escapePath(sessionID)+"/wait", body, &out); err != nil {
		return WaitResult{}, err
	}
	return out, nil
}

// Models reads the DSH model catalog.
func (c *Client) Models(ctx context.Context, caller Caller) (ModelCatalog, error) {
	var out ModelCatalog
	if err := c.do(ctx, caller, http.MethodGet, "/v1/models", nil, &out); err != nil {
		return ModelCatalog{}, err
	}
	return out, nil
}

func escapePath(value string) string {
	return strings.ReplaceAll(strings.TrimSpace(value), "/", "%2F")
}

// readTokenFile reads a non-empty shared token.
func readTokenFile(file string) (string, error) {
	if strings.TrimSpace(file) == "" {
		return "", errors.New("共享令牌文件未配置")
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("读取 DSH 桥接令牌失败: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("DSH 桥接令牌文件为空: %s", file)
	}
	return token, nil
}

// ensureTokenFile returns the shared token, creating the file with a random
// value when missing. Both Canmao and the DSH plugin use the same rule, so
// whichever side starts first creates it and the other reads it.
func ensureTokenFile(file string) (string, error) {
	if strings.TrimSpace(file) == "" {
		return "", errors.New("共享令牌文件未配置")
	}
	if token, err := readTokenFile(file); err == nil {
		return token, nil
	}
	if _, err := os.Stat(file); err == nil {
		// The file exists but is empty/unreadable as a token: do not overwrite it.
		return "", fmt.Errorf("DSH 桥接令牌文件为空: %s", file)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("读取 DSH 桥接令牌失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", fmt.Errorf("创建令牌目录失败: %w", err)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("生成令牌失败: %w", err)
	}
	token := hex.EncodeToString(raw)
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return readTokenFile(file)
		}
		return "", fmt.Errorf("写入令牌文件失败: %w", err)
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("写入令牌文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("写入令牌文件失败: %w", err)
	}
	return token, nil
}
