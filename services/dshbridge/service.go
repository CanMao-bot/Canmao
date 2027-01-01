package dshbridge

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/services/authority"
	hooksvc "gobot/services/hooks"
	hookstore "gobot/store/hooks"
	"gobot/store/perm"
	"gobot/store/session"
)

// TurnRunner runs one merged hook round in a Canmao session. *ai.Service
// implements it; keeping the interface here avoids an import cycle.
type TurnRunner interface {
	RunHookTurn(ctx context.Context, req hooksvc.TurnRequest) (string, error)
}

// Options configures the Canmao-side bridge service.
type Options struct {
	ListenAddr string        // wake callback listen address, default 127.0.0.1:39872
	DSHURL     string        // DSH bridge URL, default http://127.0.0.1:39871
	TokenFile  string        // shared token file, default <data dir>/dsh-bridge/token
	Timeout    time.Duration // DSH request timeout, default 20s
	DataDir    string        // Canmao data dir (used for the default token path)
	Bot        *core.Bot
	Perm       *perm.Store
	Sessions   *session.Store
	Runner     TurnRunner
	Logf       func(format string, args ...interface{})
}

// Service is the Canmao-side DSH bridge: it provides AI tools and a loopback
// HTTP endpoint that DSH calls when a task turn completes.
type Service struct {
	opts   Options
	client *Client
	links  *linkStore
	logf   func(format string, args ...interface{})

	seenMu sync.Mutex
	seen   map[string]time.Time

	wakeMu   sync.Mutex
	wakeSrv  *http.Server
	listener net.Listener

	closeOnce sync.Once
}

// New prepares the bridge (creates the shared token file when missing and
// loads the session link map).
func New(opts Options) (*Service, error) {
	if strings.TrimSpace(opts.ListenAddr) == "" {
		opts.ListenAddr = "127.0.0.1:39872"
	}
	if strings.TrimSpace(opts.DSHURL) == "" {
		opts.DSHURL = "http://127.0.0.1:39871"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 20 * time.Second
	}
	if opts.Logf == nil {
		opts.Logf = log.Printf
	}
	if strings.TrimSpace(opts.TokenFile) == "" {
		if strings.TrimSpace(opts.DataDir) == "" {
			return nil, errors.New("dshbridge: token file or data dir is required")
		}
		opts.TokenFile = filepath.Join(opts.DataDir, "dsh-bridge", "token")
	}
	if _, err := ensureTokenFile(opts.TokenFile); err != nil {
		return nil, err
	}
	dir := filepath.Dir(opts.TokenFile)
	links, err := loadLinks(filepath.Join(dir, "links.json"))
	if err != nil {
		return nil, err
	}
	return &Service{
		opts:   opts,
		client: NewClient(opts.DSHURL, opts.TokenFile, filepath.Join(dir, "endpoint.json"), opts.Timeout),
		links:  links,
		logf:   opts.Logf,
		seen:   make(map[string]time.Time),
	}, nil
}

// Client exposes the bridge HTTP client (used by tools and tests).
func (s *Service) Client() *Client { return s.client }

// DSHURL returns the effective DSH bridge URL (endpoint.json when present,
// otherwise the configured default).
func (s *Service) DSHURL() string { return s.client.base() }

// Start begins listening for DSH completion callbacks.
func (s *Service) Start() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", s.handleHealth)
	mux.HandleFunc("/v1/dsh/wake", s.handleWake)
	listener, err := net.Listen("tcp", s.opts.ListenAddr)
	if err != nil {
		return fmt.Errorf("dshbridge: listen %s: %w", s.opts.ListenAddr, err)
	}
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	s.wakeMu.Lock()
	s.listener = listener
	s.wakeSrv = server
	s.wakeMu.Unlock()
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("[dshbridge] 唤醒服务停止: %v", err)
		}
	}()
	return nil
}

// Addr returns the actual listen address (useful when ListenAddr used port 0).
func (s *Service) Addr() string {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.opts.ListenAddr
}

// Close stops the wake listener.
func (s *Service) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.wakeMu.Lock()
		server := s.wakeSrv
		s.wakeMu.Unlock()
		if server == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err = server.Shutdown(ctx)
	})
	return err
}

func (s *Service) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "service": "canmao-dsh-bridge"})
}

// WakePayload is the body DSH posts when a task turn finishes.
type WakePayload struct {
	Event     string          `json:"event"`
	Version   int             `json:"version"`
	SessionID string          `json:"sessionId"`
	Title     string          `json:"title"`
	Cwd       string          `json:"cwd"`
	Status    string          `json:"status"`
	Reason    json.RawMessage `json:"reason"`
	Turn      int             `json:"turn"`
	Output    string          `json:"output"`
	At        int64           `json:"at"`
}

func (s *Service) handleWake(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]interface{}{"ok": false, "error": "method not allowed"})
		return
	}
	token, err := readTokenFile(s.opts.TokenFile)
	if err != nil || !tokenMatch(bearerToken(r), token) {
		writeJSON(w, http.StatusUnauthorized, map[string]interface{}{"ok": false, "error": "unauthorized"})
		return
	}
	var payload WakePayload
	if err := decodeJSONBody(r, 1<<20, &payload); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": err.Error()})
		return
	}
	if strings.TrimSpace(payload.SessionID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"ok": false, "error": "sessionId is required"})
		return
	}
	// Answer immediately: the Canmao turn can take minutes and DSH retries a
	// callback it did not see acknowledged.
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true})
	go s.dispatchWake(payload)
}

func (s *Service) dispatchWake(payload WakePayload) {
	if s.opts.Runner == nil || s.opts.Sessions == nil {
		s.logf("[dshbridge] 唤醒被跳过：服务未完整装配")
		return
	}
	key := fmt.Sprintf("%s:%d:%s", payload.SessionID, payload.Turn, payload.Status)
	if !s.markSeen(key) {
		return
	}
	link, ok := s.links.get(payload.SessionID)
	if ok {
		// A stale link (Canmao session deleted/switched away) must not break the wake.
		if se, err := s.opts.Sessions.Get(link.ParentSession); err != nil || se == nil {
			ok = false
		} else if link.Scope == "group" && se.GroupID != link.GroupID {
			ok = false
		} else if link.Scope == "private" && link.UserID != "" && se.UserID != "" && se.UserID != link.UserID {
			ok = false
		}
	}
	if !ok {
		link, ok = s.masterLink()
	}
	if !ok {
		s.logf("[dshbridge] 收到 DSH 完成通知但找不到可唤醒的 Canmao 会话 session=%s", payload.SessionID)
		return
	}
	event := hooksvc.TurnRequest{
		ParentSession: link.ParentSession,
		Scope:         link.Scope,
		GroupID:       link.GroupID,
		UserID:        link.UserID,
		ActorID:       link.ActorID,
		// Keep every tool (including speech tools): the AI decides whether and
		// how to speak. The scheduler only wakes the session.
		Announce: true,
		BatchID:  "dsh:" + key,
		Events: []hookstore.Event{{
			ParentSession: link.ParentSession,
			Scope:         link.Scope,
			GroupID:       link.GroupID,
			UserID:        link.UserID,
			ActorID:       link.ActorID,
			TaskID:        payload.SessionID,
			Event:         hookEventName(payload.Status),
			Announce:      true,
			Payload:       wakeSummary(payload),
			DedupKey:      "dsh:" + key,
			BatchID:       "dsh:" + key,
		}},
		UsageCategory: core.UsageCategoryAux + "dsh",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if _, err := s.opts.Runner.RunHookTurn(ctx, event); err != nil {
		s.logf("[dshbridge] 唤醒轮执行失败 session=%s: %v", payload.SessionID, err)
		return
	}
	s.logf("[dshbridge] 已唤醒 Canmao 会话 session=%s parent=%d status=%s", payload.SessionID, link.ParentSession, payload.Status)
}

func (s *Service) masterLink() (linkRecord, bool) {
	if s.opts.Bot == nil || s.opts.Bot.Cfg == nil || s.opts.Sessions == nil {
		return linkRecord{}, false
	}
	master := strings.TrimSpace(s.opts.Bot.Cfg.Bot.MasterID)
	if master == "" {
		return linkRecord{}, false
	}
	se, err := s.opts.Sessions.Lookup("private", "", master)
	if err != nil || se == nil {
		return linkRecord{}, false
	}
	now := time.Now().Unix()
	return linkRecord{
		ParentSession: se.ID,
		Scope:         "private",
		UserID:        master,
		ActorID:       master,
		CreatedAt:     now,
		UpdatedAt:     now,
	}, true
}

func (s *Service) markSeen(key string) bool {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	now := time.Now()
	for k, at := range s.seen {
		if now.Sub(at) > 15*time.Minute {
			delete(s.seen, k)
		}
	}
	if _, exists := s.seen[key]; exists {
		return false
	}
	s.seen[key] = now
	return true
}

func hookEventName(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed":
		return "finished"
	case "aborted", "interrupted", "forked":
		return "cancelled"
	case "error", "blocked", "max-tokens":
		return "failed"
	default:
		return "finished"
	}
}

func wakeSummary(p WakePayload) string {
	var b strings.Builder
	b.WriteString("DSH（DeepSeek Harness）任务轮次结束\n")
	fmt.Fprintf(&b, "会话: %s\n", p.SessionID)
	if strings.TrimSpace(p.Title) != "" {
		fmt.Fprintf(&b, "标题: %s\n", p.Title)
	}
	if strings.TrimSpace(p.Status) != "" {
		fmt.Fprintf(&b, "状态: %s\n", p.Status)
	}
	if p.Turn > 0 {
		fmt.Fprintf(&b, "轮次: %d\n", p.Turn)
	}
	if strings.TrimSpace(p.Cwd) != "" {
		fmt.Fprintf(&b, "工作目录: %s\n", p.Cwd)
	}
	out := strings.TrimSpace(p.Output)
	if out == "" {
		b.WriteString("最终输出: （这一轮没有文本输出）")
		return b.String()
	}
	b.WriteString("最终输出:\n")
	b.WriteString(truncateRunes(out, 4000))
	return b.String()
}

func truncateRunes(value string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= max {
		return value
	}
	return string(runes[:max]) + "\n…（已截断）"
}

func bearerToken(r *http.Request) string {
	header := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(header) < 7 || !strings.EqualFold(header[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(header[7:])
}

func tokenMatch(provided, expected string) bool {
	if provided == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func writeJSON(w http.ResponseWriter, status int, payload interface{}) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "encoding failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func decodeJSONBody(r *http.Request, limit int64, out interface{}) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > limit {
		return errors.New("request body is too large")
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		return errors.New("empty body")
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		return errors.New("invalid JSON body")
	}
	return nil
}

// ---- Canmao session link map ----

type linkRecord struct {
	ParentSession int64  `json:"parent_session"`
	Scope         string `json:"scope"`
	GroupID       string `json:"group_id"`
	UserID        string `json:"user_id"`
	ActorID       string `json:"actor_id"`
	Title         string `json:"title,omitempty"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
}

type linkStore struct {
	mu       sync.Mutex
	file     string
	sessions map[string]linkRecord
}

func loadLinks(file string) (*linkStore, error) {
	store := &linkStore{file: file, sessions: map[string]linkRecord{}}
	data, err := os.ReadFile(file)
	if err != nil {
		if os.IsNotExist(err) {
			return store, nil
		}
		return nil, fmt.Errorf("dshbridge: read links: %w", err)
	}
	var payload struct {
		Sessions map[string]linkRecord `json:"sessions"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		// A damaged link file must not stop the bridge; start empty.
		return store, nil
	}
	if payload.Sessions != nil {
		store.sessions = payload.Sessions
	}
	return store, nil
}

func (l *linkStore) get(sessionID string) (linkRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rec, ok := l.sessions[sessionID]
	return rec, ok
}

func (l *linkStore) put(sessionID string, rec linkRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().Unix()
	if rec.CreatedAt == 0 {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	l.sessions[sessionID] = rec
	l.pruneLocked(500)
	return l.saveLocked()
}

func (l *linkStore) pruneLocked(max int) {
	if len(l.sessions) <= max {
		return
	}
	type entry struct {
		id string
		at int64
	}
	entries := make([]entry, 0, len(l.sessions))
	for id, rec := range l.sessions {
		entries = append(entries, entry{id: id, at: rec.UpdatedAt})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].at < entries[j].at })
	for _, e := range entries[:len(entries)-max] {
		delete(l.sessions, e.id)
	}
}

func (l *linkStore) saveLocked() error {
	if strings.TrimSpace(l.file) == "" {
		return nil
	}
	payload := struct {
		Version  int                   `json:"version"`
		Sessions map[string]linkRecord `json:"sessions"`
	}{Version: 1, Sessions: l.sessions}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.file), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", l.file, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, l.file); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ---- session + authority helpers ----

func (s *Service) scopeOf(ev *core.Event) (scope, groupID, userID string) {
	if ev == nil {
		return "", "", ""
	}
	if ev.IsGroup() {
		if s.opts.Bot != nil && s.opts.Bot.Cfg != nil && s.opts.Bot.Cfg.AI.SessionMode == "separate" {
			return "group", ev.GroupID, ev.UserID
		}
		return "group", ev.GroupID, ""
	}
	return "private", "", ev.UserID
}

func (s *Service) callerFromContext(ctx context.Context) (Caller, error) {
	ev := core.EventFrom(ctx)
	if ev == nil || strings.TrimSpace(ev.UserID) == "" {
		return Caller{}, errors.New("无法确认发起人，拒绝操作 DSH")
	}
	level, _ := authority.LevelOf(s.opts.Bot, s.opts.Perm, ev, false)
	if level < authority.LevelSuper {
		return Caller{}, errors.New("仅主人或管理员可以使用 DSH 控制")
	}
	role := "admin"
	if level >= authority.LevelMaster {
		role = "master"
	}
	return Caller{Actor: ev.UserID, Role: role}, nil
}

func (s *Service) authorizeTool(ctx context.Context, _ map[string]interface{}) error {
	_, err := s.callerFromContext(ctx)
	return err
}

func (s *Service) linkSession(ctx context.Context, sessionID, title string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	rec, ok := s.currentCanmaoSession(ctx)
	if !ok {
		return
	}
	rec.Title = title
	if err := s.links.put(sessionID, rec); err != nil {
		s.logf("[dshbridge] 保存会话关联失败: %v", err)
	}
}

func (s *Service) currentCanmaoSession(ctx context.Context) (linkRecord, bool) {
	if s.opts.Sessions == nil {
		return linkRecord{}, false
	}
	ev := core.EventFrom(ctx)
	var se *session.Session
	if id := core.UsageSession(ctx); id > 0 {
		if got, err := s.opts.Sessions.Get(id); err == nil && got != nil {
			se = got
		}
	}
	if se == nil && ev != nil {
		scope, gid, uid := s.scopeOf(ev)
		if got, err := s.opts.Sessions.Lookup(scope, gid, uid); err == nil && got != nil {
			se = got
		}
	}
	if se == nil {
		return linkRecord{}, false
	}
	actor := ""
	if ev != nil {
		actor = ev.UserID
	}
	return linkRecord{
		ParentSession: se.ID,
		Scope:         se.Scope,
		GroupID:       se.GroupID,
		UserID:        se.UserID,
		ActorID:       actor,
	}, true
}

func (s *Service) timeout() time.Duration {
	if s.opts.Timeout <= 0 {
		return 20 * time.Second
	}
	return s.opts.Timeout
}
