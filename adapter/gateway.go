package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tencent-connect/botgo/constant"
)

const (
	// intentGroupAndC2C 不含未 @ 的群消息(这一位覆盖群 @ 与单聊)。之前这里写着
	// "含全量群消息"是错的, 会让人以为声明了它就能收到群里所有发言, 从而把
	// "看不到别人说话"误判成业务层过滤。
	intentGroupAndC2C = 1 << 25 // 群 @ 消息、单聊消息、机器人加入或移出群
	intentGroupMember = 1 << 24 // 入群申请、群成员加入或退出
	// intentFullGroupMsg 只是 B16 引入的实验位, 不是接收未 @ 群消息的开关。
	// 2026-12-10 真机实测(22:56-22:58):
	//   - 只声明 1<<25 时收到 24 条 GROUP_MESSAGE_CREATE, 0 dropped, 连接就绪 1 次;
	//   - 加声明 1<<31 后 identify 被直接拒绝, 日志连续出现「平台判定会话无效,
	//     需要重新鉴权」, 退避 1→2→4→8→16→32→60s, 从未就绪。
	// 全量群消息的实际打开方式是管理端「接收所有消息」开关, 事件仍走 1<<25。
	// 未授权 intent 的后果是 4009 会话无效死循环, 不是 4014; 因此默认不声明,
	// 仅在显式实验开关打开时才带上这一位。
	intentFullGroupMsg = 1 << 31
)

// 事件网关的 op 码
const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opResume         = 6
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatAck   = 11
)

// 平台关闭连接时使用的事件网关状态码
const (
	closeAuthFailed     = 4004
	closeSessionInvalid = 4006
	// closeSessionTimeout=4009 是 2026-12-10 真机里声明未授权 intent 后的实际
	// 表现: 平台拒绝 identify, 日志为「平台判定会话无效, 需要重新鉴权」。
	// 4014 一次都没出现, 所以熔断不能只挂在 4014 上。
	closeSessionTimeout    = 4009
	closeIntentsDisallowed = 4014
	closeBotOffline        = 4914
	closeBotBanned         = 4915
)

var errBotUnavailable = errors.New("机器人已下线或被封禁, 平台拒绝连接")

// maxGatewayFrame 单个事件帧的上限。
const maxGatewayFrame = 8 << 20

// Verify 校验接入凭据: 向平台申请一次访问令牌。凭据无效时立即返回错误,
// 供启动阶段快速失败。
func (c *QQBot) Verify() error {
	c.apiMu.RLock()
	tokenSource := c.tokenSrc
	c.apiMu.RUnlock()
	if _, err := tokenSource.Token(); err != nil {
		if detail := c.tokenFailure(); detail != nil {
			return fmt.Errorf("获取访问令牌失败, 请检查 qqbot.app_id 与 qqbot.secret: %w", detail)
		}
		return fmt.Errorf("获取访问令牌失败, 请检查网络以及 qqbot.app_id 与 qqbot.secret: %w", err)
	}
	return nil
}

// tokenFailure 直接向令牌接口查询失败原因。平台在凭据无效时仍返回 HTTP 200,
// 错误只体现在响应体的 code 中; SDK 会先在解析上失败, 从而掩盖真实原因。
// 凭据本身有效(失败来自网络或平台临时问题)时返回 nil。
func (c *QQBot) tokenFailure() error {
	body, err := json.Marshal(map[string]string{"appId": c.appID, "clientSecret": c.secret})
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, constant.TokenDomain+"/app/getAppAccessToken", bytes.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var out struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out) != nil || out.Code == 0 {
		return nil
	}
	return &APIError{Action: "get_access_token", Status: resp.StatusCode, Code: out.Code, Message: out.Message}
}

// Start 阻塞接收事件, 直到 ctx 结束。连接中断后自动重连。
func (c *QQBot) Start(ctx context.Context) error {
	if err := c.Verify(); err != nil {
		return err
	}
	c.loadBotInfo(ctx)
	for {
		err := c.runSession(ctx)
		if ctx.Err() != nil {
			return nil
		}
		wait := c.nextDelay(err)
		logPrintf("[adapter] 事件连接中断: %v, %v 后重连", err, wait)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

func (c *QQBot) loadBotInfo(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var info struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	if err := c.call(ctx, "GET", "/users/@me", "get_bot_info", nil, nil, &info); err != nil {
		logPrintf("[adapter] 获取机器人信息失败: %v", err)
		return
	}
	c.selfMu.Lock()
	if info.ID != "" {
		c.selfID = info.ID
	}
	c.selfMu.Unlock()
	logPrintf("[adapter] 机器人: %s (%s)", info.Username, info.ID)
}

// ---- 重连退避 ----

type backoffState struct {
	mu    sync.Mutex
	delay time.Duration
}

func (b *backoffState) current() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.delay == 0 {
		b.delay = time.Second
	}
	return b.delay
}

func (b *backoffState) grow() {
	b.mu.Lock()
	b.delay *= 2
	if b.delay > time.Minute {
		b.delay = time.Minute
	}
	b.mu.Unlock()
}

func (b *backoffState) reset() {
	b.mu.Lock()
	b.delay = 0
	b.mu.Unlock()
}

// nextDelay 返回下次重连前的等待时间。机器人被下架或封禁时拉长间隔。
func (c *QQBot) nextDelay(err error) time.Duration {
	if errors.Is(err, errBotUnavailable) {
		return 5 * time.Minute
	}
	wait := c.backoff.current()
	c.backoff.grow()
	return wait
}

// ---- 会话 ----

// wsFrame 是事件网关的帧。事件类消息的 event_id 取最外层的 id。
type wsFrame struct {
	Op int             `json:"op"`
	S  *int64          `json:"s"`
	ID string          `json:"id"`
	T  string          `json:"t"`
	D  json.RawMessage `json:"d"`
}

// gatewayURL 返回事件网关地址。平台限制该接口的调用频率, 因此缓存结果。
func (c *QQBot) gatewayURL(ctx context.Context) (string, error) {
	c.gwMu.Lock()
	cached, at := c.gwURL, c.gwAt
	c.gwMu.Unlock()
	if cached != "" && time.Since(at) < 30*time.Minute {
		return cached, nil
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := c.call(ctx, "GET", "/gateway", "get_gateway", nil, nil, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", errors.New("平台未返回事件网关地址")
	}
	c.gwMu.Lock()
	c.gwURL, c.gwAt = out.URL, time.Now()
	c.gwMu.Unlock()
	return out.URL, nil
}

func (c *QQBot) runSession(ctx context.Context) error {
	wsURL, err := c.gatewayURL(ctx)
	if err != nil {
		return err
	}
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		// 网关地址可能已经更换, 下次重新获取。
		c.gwMu.Lock()
		c.gwAt = time.Time{}
		c.gwMu.Unlock()
		return fmt.Errorf("连接事件网关失败: %w", err)
	}
	started := time.Now()
	sess := &gatewaySession{cli: c, conn: conn}
	err = sess.run(ctx)
	_ = conn.Close()
	if err == nil || time.Since(started) > 5*time.Minute {
		c.backoff.reset()
	}
	return err
}

type gatewaySession struct {
	cli     *QQBot
	conn    *websocket.Conn
	writeMu sync.Mutex
	ackAt   atomic.Int64
}

func (s *gatewaySession) send(v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return s.conn.WriteMessage(websocket.TextMessage, data)
}

func (s *gatewaySession) seqValue() interface{} {
	if seq := s.cli.seq.Load(); seq > 0 {
		return seq
	}
	return nil
}

func (s *gatewaySession) run(ctx context.Context) error {
	c := s.cli
	// 会话一结束就不再宣称"事件会话已就绪"; 断线期间自述必须是"未知"。
	defer c.sessionReady.Store(false)
	s.conn.SetReadLimit(maxGatewayFrame)
	interval, err := s.awaitHello()
	if err != nil {
		return err
	}
	_ = s.conn.SetReadDeadline(time.Time{})

	token, err := c.currentToken().Token()
	if err != nil {
		return fmt.Errorf("获取访问令牌失败: %w", err)
	}
	c.sessionMu.Lock()
	sessionID := c.sessionID
	c.sessionMu.Unlock()
	if c.seq.Load() > 0 && sessionID != "" {
		err = s.send(map[string]interface{}{"op": opResume, "d": oauthResume{
			Token: "QQBot " + token.AccessToken, SessionID: sessionID, Seq: c.seq.Load(),
		}})
		if err != nil {
			c.clearSession()
			return err
		}
	} else {
		c.clearSession()
		c.seq.Store(0)
		err = s.send(map[string]interface{}{"op": opIdentify, "d": oauthIdentity{
			Token:      "QQBot " + token.AccessToken,
			Intents:    c.identifyIntents(),
			Shard:      []int{0, 1},
			Properties: map[string]string{"$os": runtime.GOOS, "$browser": "canmao", "$device": "canmao"},
		}})
		if err != nil {
			return err
		}
	}

	stop := make(chan struct{})
	var beat sync.WaitGroup
	beat.Add(1)
	go func() {
		defer beat.Done()
		s.heartbeat(ctx, interval, stop)
	}()
	readErr := s.readLoop(ctx)
	close(stop)
	beat.Wait()
	return readErr
}

// identifyIntents 按当前降级状态组装 identify 的 intent 位。
// 每一位都可能被平台以 4014 单独拒绝, 所以顺序是:
// 全量群消息(1<<31) → 群成员事件(1<<24) → 基础 1<<25 裸跑。
func (c *QQBot) identifyIntents() int {
	intents := intentGroupAndC2C
	if c.fullGroupMsg.Load() {
		intents |= intentFullGroupMsg
	}
	if c.memberEvents.Load() {
		intents |= intentGroupMember
	}
	return intents
}

type oauthIdentity struct {
	Token      string            `json:"token"`
	Intents    int               `json:"intents"`
	Shard      []int             `json:"shard"`
	Properties map[string]string `json:"properties"`
}

type oauthResume struct {
	Token     string `json:"token"`
	SessionID string `json:"session_id"`
	Seq       int64  `json:"seq"`
}

// awaitHello 等待平台的首个 Hello 帧, 取出心跳周期。
func (s *gatewaySession) awaitHello() (time.Duration, error) {
	_ = s.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	for {
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			return 0, fmt.Errorf("等待事件网关 Hello 失败: %w", err)
		}
		var frame struct {
			Op int `json:"op"`
			D  struct {
				HeartbeatInterval int `json:"heartbeat_interval"`
			} `json:"d"`
		}
		if json.Unmarshal(data, &frame) != nil || frame.Op != opHello {
			continue
		}
		interval := time.Duration(frame.D.HeartbeatInterval) * time.Millisecond
		if interval < time.Second {
			interval = 45 * time.Second
		}
		return interval, nil
	}
}

func (s *gatewaySession) heartbeat(ctx context.Context, interval time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.ackAt.Store(time.Now().UnixNano())
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-ticker.C:
			if time.Since(time.Unix(0, s.ackAt.Load())) > 2*interval {
				// 连续两个周期未收到心跳确认, 关闭连接以触发重连。
				_ = s.conn.SetReadDeadline(time.Now())
				return
			}
			if err := s.send(map[string]interface{}{"op": opHeartbeat, "d": s.seqValue()}); err != nil {
				return
			}
		}
	}
}

func (s *gatewaySession) readLoop(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_, data, err := s.conn.ReadMessage()
		if err != nil {
			return s.closeReason(err)
		}
		var frame wsFrame
		if json.Unmarshal(data, &frame) != nil {
			continue
		}
		switch frame.Op {
		case opDispatch:
			if frame.S != nil {
				s.cli.seq.Store(*frame.S)
			}
			if frame.T == "READY" {
				s.cli.ready(frame.D)
				continue
			}
			s.cli.dispatch(frame)
		case opHeartbeatAck:
			s.ackAt.Store(time.Now().UnixNano())
		case opHeartbeat:
			_ = s.send(map[string]interface{}{"op": opHeartbeat, "d": s.seqValue()})
		case opReconnect:
			return errors.New("平台要求重新连接")
		case opInvalidSession:
			s.cli.clearSession()
			return errors.New("平台判定会话无效, 需要重新鉴权")
		}
	}
}

// ready 记录会话标识, 断线后用于续传遗漏的事件。
func (c *QQBot) ready(raw json.RawMessage) {
	var data struct {
		SessionID string `json:"session_id"`
		User      struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
	}
	if json.Unmarshal(raw, &data) != nil {
		return
	}
	c.sessionMu.Lock()
	c.sessionID = data.SessionID
	c.sessionMu.Unlock()
	c.sessionReady.Store(true)
	c.selfMu.Lock()
	if data.User.ID != "" {
		c.selfID = data.User.ID
	}
	c.selfMu.Unlock()
	logPrintf("[adapter] 事件连接已就绪: %s", data.User.Username)
}

func (c *QQBot) clearSession() {
	c.sessionMu.Lock()
	c.sessionID = ""
	c.sessionMu.Unlock()
	c.sessionReady.Store(false)
}

// closeReason 把平台的状态码转换为可读的连接中断原因, 并处理需要调整的状态。
func (s *gatewaySession) closeReason(err error) error {
	closeErr, ok := err.(*websocket.CloseError)
	if !ok {
		return err
	}
	switch closeErr.Code {
	case closeBotOffline, closeBotBanned:
		return errBotUnavailable
	case closeIntentsDisallowed:
		// 分级降级, 不许一把梭: 第一次摘最贵的 1<<31(全量群消息), 第二次才摘
		// 1<<24(群成员事件), 之后保持 1<<25 裸跑。这样新声明的 intent 即使
		// 没拿到权限, 最多让连接重启两次, 不会因为反复 4014 起不来。
		switch {
		case s.cli.fullGroupMsg.CompareAndSwap(true, false):
			logPrintf("[adapter] 平台拒绝全量群消息订阅(4014), 已摘除 1<<31, 保留群成员事件后重连")
		case s.cli.memberEvents.CompareAndSwap(true, false):
			logPrintf("[adapter] 平台再次拒绝(4014), 1<<31 未声明或已摘除, 已摘除群成员事件 1<<24, 仅保留 @ 与单聊事件")
		default:
			logPrintf("[adapter] 平台拒绝基础事件订阅(4014), 已无可摘除的 intent, 保持 1<<25 重试")
		}
		s.cli.clearSession()
		return errors.New("平台拒绝了事件订阅权限")
	case closeAuthFailed:
		s.cli.resetAuth()
		s.cli.clearSession()
		return errors.New("事件网关鉴权失败, 已刷新访问令牌")
	case closeSessionInvalid, closeSessionTimeout:
		s.cli.clearSession()
		return errors.New("事件会话已失效, 将重新鉴权")
	}
	return err
}

// dispatch 把事件帧转换后投递给业务层。
func (c *QQBot) dispatch(frame wsFrame) {
	defer func() {
		if r := recover(); r != nil {
			logPrintf("[adapter] 处理事件 %s 异常: %v", frame.T, r)
		}
	}()
	switch frame.T {
	case eventGroupATMessage, eventGroupMessage, eventC2CMessage:
		c.onMessageEvent(frame.T, frame.D, frame.ID)
	case "GROUP_ADD_ROBOT", "GROUP_DEL_ROBOT", "GROUP_MEMBER_ADD", "GROUP_MEMBER_REMOVE",
		"FRIEND_ADD", "FRIEND_DEL", "GROUP_MSG_RECEIVE", "GROUP_MSG_REJECT", "C2C_MSG_RECEIVE", "C2C_MSG_REJECT":
		c.onNoticeEvent(frame.T, frame.D)
	case "GROUP_JOIN_REQUEST":
		c.onJoinRequest(frame.D)
	}
}
