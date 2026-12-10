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
	"strings"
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

// identify 失败熔断参数。
//
// 2026-12-10 真机: 声明未授权 intent 后 identify 被 4009 拒绝, 旧代码只把
// 4014 当降级信号, 退避一路涨到 60s, bot 几分钟起不来。这里改成按"连续
// 未收到 READY"计数, 每 3 次摘一个可选 intent, 并把 identify 阶段的退避
// 封顶到 5s: 无论 intent/权限怎么误配, 都不会无限退避。
const (
	identifyFailureLimit = 3
	identifyRetryMax     = 5 * time.Second
	// identifyReadyTimeout 是 identify 发出后等待 READY 的上限。握手成功但
	// 平台既不回 READY 也不关连接时, 不能无限等下去。
	identifyReadyTimeout = 15 * time.Second
)

// gatewayIdentifyError 标记"identify 已发出但会话没有就绪"的失败, 供
// nextDelay 使用更短的退避上限。4009/4004/READY 超时都会落到这里。
type gatewayIdentifyError struct{ Err error }

func (e *gatewayIdentifyError) Error() string {
	if e.Err == nil {
		return "identify 未被平台确认(未收到 READY)"
	}
	return "identify 未被平台确认(未收到 READY): " + e.Err.Error()
}

func (e *gatewayIdentifyError) Unwrap() error { return e.Err }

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

// nextDelay 返回下次重连前的等待时间。机器人被下架或封禁时拉长间隔;
// identify 阶段的失败(4009/鉴权/READY 超时)封顶 5s, 保证 intent 误配时
// 仍会快速重试并在第 4/7 次尝试时换用更小的 intents。
func (c *QQBot) nextDelay(err error) time.Duration {
	if errors.Is(err, errBotUnavailable) {
		return 5 * time.Minute
	}
	var identifyErr *gatewayIdentifyError
	if errors.As(err, &identifyErr) {
		wait := c.backoff.current()
		if wait > identifyRetryMax {
			wait = identifyRetryMax
		}
		c.backoff.grow()
		return wait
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
	// endSession 必须在 run 返回后读取标志: identify 是在 run 里发出的,
	// 提前读永远是 false, 会让 READY 超时/握手后无 READY 的失败完全不计入熔断。
	identifySent, readySeen := c.endSession(ctx, sess)
	if err == nil || time.Since(started) > 5*time.Minute {
		c.backoff.reset()
	}
	// 会话已发起鉴权(identify 或 resume)却没就绪: 无论是平台回 4009、
	// 鉴权被拒还是干脆不回 READY, 都按会话未就绪处理, 让退避封顶。
	if ctx.Err() == nil && (identifySent || sess.failureCounted.Load()) && !readySeen {
		if err == nil {
			err = errors.New("会话未就绪(未收到 READY)")
		}
		err = &gatewayIdentifyError{Err: err}
	}
	return err
}

// endSession 在会话结束后读取结果并更新熔断状态。
// 读取必须发生在 run 返回之后; 这是唯一入口, 避免在 run 之前误读 false。
func (c *QQBot) endSession(ctx context.Context, sess *gatewaySession) (identifySent, readySeen bool) {
	identifySent = sess.identifySent.Load()
	readySeen = sess.readySeen.Load()
	if ctx.Err() == nil {
		c.finishSession(identifySent, readySeen, sess.failureCounted.Load())
	}
	return identifySent, readySeen
}

// finishSession 在会话结束后更新连续 identify 失败计数。成功收到 READY
// 的会话清零; 只有真正发过 identify 的会话才计数, 连不上网关不算。
func (c *QQBot) finishSession(identifySent, readySeen, alreadyCounted bool) {
	if readySeen {
		c.identifyFailures.Store(0)
		c.backoff.reset()
		return
	}
	if !identifySent || alreadyCounted {
		return
	}
	c.noteIdentifyFailure()
}

// noteIdentifyFailure 记录一次"identify 未就绪"。每连续 3 次摘掉一个可选
// intent: 先 1<<24(群成员事件), 再实验位 1<<31, 之后保持 1<<25 裸跑。
// 摘除状态在本进程内不恢复, 避免一摘一恢复来回抖。
func (c *QQBot) noteIdentifyFailure() {
	n := c.identifyFailures.Add(1)
	if n == 1 {
		logPrintf("[adapter] identify 未获平台确认(第 1 次), 当前 intents=%s; 退避将封顶 %v", describeIntents(c.identifyIntents()), identifyRetryMax)
	}
	if n%identifyFailureLimit != 0 {
		return
	}
	switch {
	case c.memberEvents.CompareAndSwap(true, false):
		logPrintf("[adapter] 连续 %d 次 identify 未就绪, 已摘除群成员事件 1<<24; 当前 intents=%s", n, describeIntents(c.identifyIntents()))
	case c.fullGroupMsg.CompareAndSwap(true, false):
		logPrintf("[adapter] 连续 %d 次 identify 未就绪, 已摘除实验位 1<<31; 当前 intents=%s", n, describeIntents(c.identifyIntents()))
	default:
		logPrintf("[adapter] 连续 %d 次 identify 未就绪, 已无可摘除的 intent, 保持 1<<25 裸跑并继续重试", n)
	}
}

// describeIntents 把 intent 位写成人能核对的短串, 供就绪/降级日志使用。
func describeIntents(v int) string {
	parts := []string{"1<<25(群@/单聊)"}
	if v&intentGroupMember != 0 {
		parts = append(parts, "1<<24(群成员)")
	}
	if v&intentFullGroupMsg != 0 {
		parts = append(parts, "1<<31(实验:全量群消息)")
	}
	return fmt.Sprintf("%#x [%s]", v, strings.Join(parts, ", "))
}

type gatewaySession struct {
	cli     *QQBot
	conn    *websocket.Conn
	writeMu sync.Mutex
	ackAt   atomic.Int64
	// identifySent 表示本会话发过 op=2(不是 resume); readySeen 表示收到过
	// READY。两者一起判断"identify 是否未就绪"。failureCounted 保证一个会话
	// 只计一次失败, 避免 closeReason 与 runSession 双计。
	identifySent   atomic.Bool
	readySeen      atomic.Bool
	failureCounted atomic.Bool
}

// noteFailure 记录本会话的一次未就绪, 同一会话最多计一次。
func (s *gatewaySession) noteFailure() {
	if s.failureCounted.CompareAndSwap(false, true) {
		s.cli.noteIdentifyFailure()
	}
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
		s.identifySent.Store(true)
		// 握手成功不代表 identify 被接受: 平台可能既不回 READY 也不关连接。
		// 给 READY 设一个上限, 超时按失败处理, 避免会话无限挂着。
		if err := s.conn.SetReadDeadline(time.Now().Add(identifyReadyTimeout)); err != nil {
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
				s.readySeen.Store(true)
				// READY 已到, 撤销 identify 的等待上限。
				_ = s.conn.SetReadDeadline(time.Time{})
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
			s.noteFailure()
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
	// 收到 READY 说明本次 identify 被接受: 连续失败清零, 退避回到最短。
	c.identifyFailures.Store(0)
	c.backoff.reset()
	c.selfMu.Lock()
	if data.User.ID != "" {
		c.selfID = data.User.ID
	}
	c.selfMu.Unlock()
	name := strings.TrimSpace(data.User.Username)
	if name == "" {
		name = "未知账号"
	}
	logPrintf("[adapter] 事件连接已就绪: %s, 当前 intents=%s", name, describeIntents(c.identifyIntents()))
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
		// 4014 也计入连续失败: 若平台反复拒绝, 熔断会继续往下摘。
		s.noteFailure()
		return errors.New("平台拒绝了事件订阅权限")
	case closeAuthFailed:
		s.cli.resetAuth()
		s.cli.clearSession()
		s.noteFailure()
		return errors.New("事件网关鉴权失败, 已刷新访问令牌")
	case closeSessionInvalid, closeSessionTimeout:
		// 2026-12-10 真机里未授权 intent 走的就是 4009, 不是 4014。
		// 这里必须计入熔断, 否则又会退避到 60s 起不来。
		s.cli.clearSession()
		s.noteFailure()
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
