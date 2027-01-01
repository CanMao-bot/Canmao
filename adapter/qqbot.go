// Package adapter 通过 QQ 官方机器人开放平台接入。鉴权、令牌刷新和 HTTP 请求通道
// 使用官方 SDK(github.com/tencent-connect/botgo)；SDK 尚未封装的接口走其透传方法。
// 事件接收由本包实现 WebSocket 会话：SDK 自带的客户端会在日志中输出消息正文与令牌，
// 且鉴权失败后不再重连，不符合本项目对日志和可用性的要求。
package adapter

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tencent-connect/botgo"
	"github.com/tencent-connect/botgo/constant"
	sdkerrs "github.com/tencent-connect/botgo/errs"
	sdklog "github.com/tencent-connect/botgo/log"
	"github.com/tencent-connect/botgo/openapi"
	"github.com/tencent-connect/botgo/token"
	"golang.org/x/oauth2"

	"gobot/core"
)

func init() {
	botgo.SetLogger(sdkLogger{})
	// 官方文档公布的令牌地址; SDK 内置的是早期使用的域名。
	constant.TokenDomain = "https://api.bot.qq.com"
}

var _ sdklog.Logger = sdkLogger{}

// sdkLogger 丢弃 SDK 的 Info/Debug 输出(其中包含令牌与消息正文), 只保留告警。
type sdkLogger struct{}

func (sdkLogger) Debug(...interface{})          {}
func (sdkLogger) Debugf(string, ...interface{}) {}
func (sdkLogger) Info(...interface{})           {}
func (sdkLogger) Infof(string, ...interface{})  {}
func (sdkLogger) Warn(v ...interface{})         { sdkWarn("WARN", v) }
func (sdkLogger) Warnf(f string, v ...interface{}) {
	sdkWarn("WARN", []interface{}{fmt.Sprintf(f, v...)})
}
func (sdkLogger) Error(v ...interface{}) { sdkWarn("ERROR", v) }
func (sdkLogger) Errorf(f string, v ...interface{}) {
	sdkWarn("ERROR", []interface{}{fmt.Sprintf(f, v...)})
}
func (sdkLogger) Sync() error { return nil }

func sdkWarn(level string, v []interface{}) {
	text := fmt.Sprint(v...)
	if r := []rune(text); len(r) > 300 {
		text = string(r[:300]) + "…"
	}
	logPrintf("[adapter] 官方 SDK %s: %s", level, text)
}

// logPrintf 输出适配层的提示; 测试可替换以捕获日志。
var logPrintf = log.Printf

// Config 官方机器人接入凭据
type Config struct {
	AppID   string
	Secret  string
	Sandbox bool
	// FullGroupMsg 是 B16 引入的实验开关: 为 true 时在 identify 里额外声明
	// 1<<31。默认 false。2026-12-10 真机实测: 平台未授权该 intent 时, identify
	// 会被直接拒绝(日志连续出现「平台判定会话无效, 需要重新鉴权」, 实测为 4009
	// 路径而不是 4014), bot 在退避中起不来。未 @ 的群消息实际由管理端
	// 「接收所有消息」开关 + 1<<25 推送, 不需要这一位。保留开关只为以后做
	// 对照实验, 不得默认开启。
	FullGroupMsg *bool
}

// QQBot 实现 core.Sender 及各能力接口。所有方法可并发调用。
type QQBot struct {
	appID   string
	secret  string
	sandbox bool

	apiMu    sync.RWMutex
	api      openapi.OpenAPI
	tokenSrc oauth2.TokenSource

	onEvent func(ev *core.Event)

	selfMu    sync.RWMutex
	selfID    string
	memberIDs map[string]string    // groupID -> 机器人在该群内的成员标识
	memberAt  map[string]time.Time // groupID -> 上次刷新时间
	refreshIn sync.Map             // groupID -> *sync.Once, 进行中的刷新

	anchors *anchorCache
	history *messageHistory
	people  *identityCache
	seen    *recentSet

	// markdown 能力记忆: 平台没有模板权限时只失败一次, 之后直接走纯文本。
	markdownMu      sync.Mutex
	markdownOff     bool
	markdownOffCode int

	// send_shape 日志去重: 只在首次发送或形态变化(降级/恢复)时打一条,
	// 避免每条消息刷屏。
	shapeMu   sync.Mutex
	shapeLast string

	// apiBaseURL 在创建时确定: 后续请求不再读取全局配置, 测试或运行期修改
	// SDK 的地址变量不会影响已创建的客户端。
	apiBaseURL string

	gwMu  sync.Mutex
	gwURL string
	gwAt  time.Time

	memberEvents atomic.Bool
	// fullGroupMsg 对应 identify 的实验位 1<<31。默认 false; 只有显式
	// qqbot.full_group_msg: true 才声明。被 4014/熔断摘掉后本进程不再声明。
	fullGroupMsg atomic.Bool
	// identifyFailures 统计连续未收到 READY 的 identify 会话数。收到 READY
	// 即清零; 每连续 3 次摘掉一个可选 intent, 进程内不恢复。
	identifyFailures atomic.Int32
	// sessionReady 表示当前事件会话已收到 READY(identify 被接受)。
	// sawNonMentioned 表示本进程确实收到过未 @ 的群消息, 两者一起用于
	// 运行时自述里的"未 @ 的群消息: 收得到/收不到/未知"。
	sessionReady    atomic.Bool
	sawNonMentioned atomic.Bool

	sessionMu sync.Mutex
	sessionID string
	seq       atomic.Int64
	backoff   backoffState
}

func New(cfg Config) (*QQBot, error) {
	if strings.TrimSpace(cfg.AppID) == "" || strings.TrimSpace(cfg.Secret) == "" {
		return nil, errors.New("qqbot.app_id 与 qqbot.secret 不能为空")
	}
	c := &QQBot{
		appID:      strings.TrimSpace(cfg.AppID),
		secret:     strings.TrimSpace(cfg.Secret),
		sandbox:    cfg.Sandbox,
		apiBaseURL: apiBaseURL(cfg.Sandbox),
		memberIDs:  map[string]string{},
		memberAt:   map[string]time.Time{},
		anchors:    newAnchorCache(),
		history:    newMessageHistory(),
		people:     newIdentityCache(),
		seen:       newRecentSet(8192),
	}
	c.memberEvents.Store(true)
	// 实验位默认关闭: FeatureOn(nil)=true 的旧语义会把未授权的 1<<31 默认
	// 声明出去, 真机实测会让 identify 被 4009 拒绝。这里只认显式 true。
	c.fullGroupMsg.Store(cfg.FullGroupMsg != nil && *cfg.FullGroupMsg)
	c.resetAuth()
	return c, nil
}

func (c *QQBot) SetEventHandler(fn func(ev *core.Event)) { c.onEvent = fn }

// DescribeTransport 报告真实接入方式: 官方 SDK + 平台环境。运行时自述只认这个,
// 不允许模型用机器上残留的 napcat/node 进程推断自己的接入层。
func (c *QQBot) DescribeTransport() core.TransportInfo {
	return core.TransportInfo{Kind: "QQ 官方机器人开放平台 SDK (botgo)", Sandbox: c.sandbox}
}

// DescribeGroupIntake 报告未 @ 群消息的接入事实。
//
// B17 真机修正: 未 @ 的群消息不是由 1<<31 声明的。1<<25 是群消息事件的基础
// intent(B16 之前就声明), 是否推送未 @ 消息由管理端「接收所有消息」开关决定。
// 因此 Declared 表示"已声明群消息事件 intent", 不再等价于"收得到"; 只有本进程
// 真的收到过未 @ 消息(Received)才是硬证据, 否则只能说未知。
func (c *QQBot) DescribeGroupIntake() core.GroupIntake {
	return core.GroupIntake{
		Declared: true,
		Ready:    c.sessionReady.Load(),
		Received: c.sawNonMentioned.Load(),
	}
}

// resetAuth 新建令牌源与请求客户端。平台提前使令牌失效时需要丢弃缓存的令牌。
func (c *QQBot) resetAuth() {
	src := token.NewQQBotTokenSource(&token.QQBotCredentials{AppID: c.appID, AppSecret: c.secret})
	var api openapi.OpenAPI
	if c.sandbox {
		api = botgo.NewSandboxOpenAPI(c.appID, src)
	} else {
		api = botgo.NewOpenAPI(c.appID, src)
	}
	api = api.WithTimeout(30 * time.Second)
	c.apiMu.Lock()
	c.api, c.tokenSrc = api, src
	c.apiMu.Unlock()
}

func (c *QQBot) apiBase() string { return c.apiBaseURL }

// apiBaseURL 返回正式或沙箱环境的接口地址。
func apiBaseURL(sandbox bool) string {
	if sandbox {
		return constant.SandBoxAPIDomain
	}
	return constant.APIDomain
}

func (c *QQBot) currentToken() oauth2.TokenSource {
	c.apiMu.RLock()
	defer c.apiMu.RUnlock()
	return c.tokenSrc
}

// APIError 是平台返回的业务错误。Code 为平台的 err_code, Status 为 HTTP 状态码。
type APIError struct {
	Action  string
	Status  int
	Code    int
	Message string
	TraceID string
}

func (e *APIError) Error() string {
	message := e.Message
	if message == "" {
		message = "平台未返回错误说明"
	}
	if e.Code != 0 {
		return fmt.Sprintf("QQ 接口 %s 失败(错误码 %d): %s", e.Action, e.Code, message)
	}
	return fmt.Sprintf("QQ 接口 %s 失败(HTTP %d): %s", e.Action, e.Status, message)
}

// 平台错误码。完整列表见官方文档「发送群聊消息」的错误码表。
const (
	codeMsgIDExpired        = 304103   // 消息ID已过期，不能回复
	codeMsgIDExpiredLate    = 40034005 // 回复消息msg_id已过期
	codeMsgIDInvalid        = 40034024 // 请求参数msg_id无效或越权
	codePassiveExhausted    = 40034128 // 被动回复时间或次数超限
	codeMessageDeduplicated = 40054005 // 消息被去重
	codeNoAppPrivilege      = 11253    // 应用无接口访问权限

	codeInvalidRequest      = 40011000 // 请求数据异常(结构或参数错)
	codeContentEmpty        = 40034030 // content 为空
	codeNoMarkdownTemplate  = 40034127 // 无 markdown 模板权限
	codeGroupActiveImage    = 40034105 // 群主动消息发送图片被拒
	codeMediaDownloadFailed = 40093007 // 富媒体文件下载失败
	codeDailyFileQuota      = 40093002 // 超过当日文件容量
)

// QQErrorInfo 描述一个平台错误码的语义。Retryable 只表示"把同一个请求原样再发一次"
// 是否安全; 业务错误码说明请求已被平台解析并拒绝, 因此这里收录的码都是不可重试的。
type QQErrorInfo struct {
	Code      int    `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
	Note      string `json:"note"`
}

var qqErrorTable = []QQErrorInfo{
	{codeMsgIDExpired, "消息ID已过期，不能回复", false, "锚点过期: 降级为主动消息"},
	{codeMsgIDExpiredLate, "回复消息msg_id已过期", false, "锚点过期: 降级为主动消息"},
	{codeMsgIDInvalid, "请求参数msg_id无效或越权", false, "锚点无效: 降级为主动消息"},
	{codePassiveExhausted, "被动回复时间或次数超限", false, "额度用尽: 降级为主动消息"},
	{codeMessageDeduplicated, "消息被去重，请检查请求msgseq", false, "同一 msg_id 的 msg_seq 必须从 1 严格递增; 原样重试只会再次被拒"},
	{codeInvalidRequest, "请求数据异常", false, "请求结构或参数不合法, 例如按钮写成 rows/buttons 而不是 row_btns/btns"},
	{codeNoAppPrivilege, "接口需要内邀白名单或应用无访问权限", false, "换接口或向平台申请权限"},
	{codeContentEmpty, "content 为空", false, "发送前补内容, 重试无意义"},
	{codeNoMarkdownTemplate, "消息发送失败，无markdown模板权限", false, "当前 app 未获得 markdown 模板, 改用文本或申请权限"},
	{codeGroupActiveImage, "群主动消息发送图片被拒", false, "主动消息不允许该媒体类型, 需在被动回复窗口内发送"},
	{codeMediaDownloadFailed, "富媒体文件下载失败", false, "平台按 url 下载失败, 改用 file_data 直传或换可访问地址"},
	{codeDailyFileQuota, "超过当日文件容量", false, "当日容量已用尽, 次日再试或改用更小的文件"},
}

var qqErrorIndex = func() map[int]QQErrorInfo {
	index := make(map[int]QQErrorInfo, len(qqErrorTable))
	for _, info := range qqErrorTable {
		index[info.Code] = info
	}
	return index
}()

// QQErrorInfoByCode 按平台错误码查询语义; 未收录的码返回 false。
func QQErrorInfoByCode(code int) (QQErrorInfo, bool) {
	info, ok := qqErrorIndex[code]
	return info, ok
}

// APIErrorRetryable 判断一个平台错误按原样重试是否安全。未收录的业务错误一律按
// 不可重试处理(保守), 网络层失败也不在这里判定: 请求可能已被平台执行, 发送类操作
// 必须由调用方核对结果, 不能自动重试。
func APIErrorRetryable(err error) bool {
	code := APIErrorCode(err)
	if code == 0 {
		return false
	}
	info, ok := QQErrorInfoByCode(code)
	if !ok {
		return false
	}
	return info.Retryable
}

// IsNoPrivilege 判断错误是否为机器人未获该接口的访问权限。
func IsNoPrivilege(err error) bool { return APIErrorCode(err) == codeNoAppPrivilege }

// APIErrorCode 返回平台错误码; 非平台业务错误返回 0。
func APIErrorCode(err error) int {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return 0
}

func wrapAPIError(ctx context.Context, action string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		// 请求已取消: 平台可能已经执行, 结果不确定。
		return fmt.Errorf("QQ 接口 %s 请求中断，执行结果不确定，请勿自动重试: %w", action, ctx.Err())
	}
	sdkErr := sdkerrs.Error(err)
	out := &APIError{Action: action, Status: sdkErr.Code(), Message: sdkErr.Text(), TraceID: sdkErr.Trace()}
	var body struct {
		ErrCode int    `json:"err_code"`
		Code    int    `json:"code"`
		Message string `json:"message"`
		TraceID string `json:"trace_id"`
	}
	if json.Unmarshal([]byte(sdkErr.Text()), &body) == nil {
		out.Code = body.ErrCode
		if out.Code == 0 {
			out.Code = body.Code
		}
		if body.Message != "" {
			out.Message = body.Message
		}
		if body.TraceID != "" {
			out.TraceID = body.TraceID
		}
		if out.Code != 0 {
			return out
		}
	}
	if sdkErr.Code() != 0 && sdkErr.Code() != 9999 {
		return out
	}
	return fmt.Errorf("QQ 接口 %s 请求失败: %w", action, err)
}

// call 调用平台接口。GET 的 params 进查询串, 其余进 JSON 请求体; out 为空时忽略响应。
func (c *QQBot) call(ctx context.Context, method, path, action string, query url.Values, body, out interface{}) error {
	target := c.apiBase() + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	data, err := c.transport(ctx, method, target, body)
	if err != nil {
		return wrapAPIError(ctx, action, err)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("QQ 接口 %s 返回了无法解析的响应: %w", action, err)
		}
	}
	return nil
}

// errNoResponse 表示请求没有得到任何 HTTP 响应, 例如网络中断或超时。
var errNoResponse = errors.New("QQ 接口请求未得到响应(网络错误或超时)")

// transport 调用官方 SDK 的透传方法。请求在网络层失败时 SDK 不返回响应对象,
// 而是对空响应取值并 panic; 这里把该 panic 转换为错误, 避免一次网络故障中断进程。
func (c *QQBot) transport(ctx context.Context, method, target string, body interface{}) (data []byte, err error) {
	defer func() {
		if r := recover(); r != nil {
			data, err = nil, errNoResponse
		}
	}()
	c.apiMu.RLock()
	api := c.api
	c.apiMu.RUnlock()
	return api.Transport(ctx, method, target, body)
}

func pathID(id string) string { return url.PathEscape(strings.TrimSpace(id)) }

// ---- 发送 ----

// sendTarget 是一次发送的目的地: groupID 非空为群消息, 否则为私聊。
type sendTarget struct {
	groupID string
	userID  string
}

func newSendTarget(groupID, userID string) (sendTarget, error) {
	groupID, userID = strings.TrimSpace(groupID), strings.TrimSpace(userID)
	if groupID != "" {
		return sendTarget{groupID: groupID}, nil
	}
	if userID == "" {
		return sendTarget{}, errors.New("未指定消息接收的群或用户")
	}
	return sendTarget{userID: userID}, nil
}

func (t sendTarget) scope() string {
	if t.groupID != "" {
		return "g:" + t.groupID
	}
	return "u:" + t.userID
}

func (t sendTarget) messagesPath() string {
	if t.groupID != "" {
		return "/v2/groups/" + pathID(t.groupID) + "/messages"
	}
	return "/v2/users/" + pathID(t.userID) + "/messages"
}

func (t sendTarget) filesPath() string {
	if t.groupID != "" {
		return "/v2/groups/" + pathID(t.groupID) + "/files"
	}
	return "/v2/users/" + pathID(t.userID) + "/files"
}

func (t sendTarget) sendAction() string {
	if t.groupID != "" {
		return "send_group_message"
	}
	return "send_private_message"
}

type messageResponse struct {
	ID      string `json:"id"`
	ExtInfo *struct {
		RefIdx string `json:"ref_idx"`
	} `json:"ext_info"`
}

// maxPassiveAge 被动回复的锚点有效期。平台允许 60 分钟, 留出网络与排队的余量。
const maxPassiveAge = 55 * time.Minute

// postMessage 发送一条消息。优先作为被动回复(携带最近一条入站消息的 msg_id);
// 该消息的回复额度已用尽或已过期时, 降级为主动消息, 受平台的主动消息频控约束。
func (c *QQBot) postMessage(ctx context.Context, target sendTarget, payload map[string]interface{}) (messageResponse, error) {
	action := target.sendAction()
	var out messageResponse
	msgID, seq := c.anchors.next(target, core.EventFrom(ctx))
	if msgID != "" {
		payload["msg_id"] = msgID
		payload["msg_seq"] = seq
	}
	err := c.call(ctx, http.MethodPost, target.messagesPath(), action, nil, payload, &out)
	if err == nil {
		return out, nil
	}
	code := APIErrorCode(err)
	if code == codeMessageDeduplicated {
		// 实测(2026-12-08): 同一 msg_id 把 msg_seq 退回旧值会返回 40054005。
		// 这是请求语义错误, 说明序号记账出错; 换一个序号重发只是掩盖 bug, 平台
		// 仍可能再次去重, 所以这里不重试, 把错误原样交给调用方。
		return out, err
	}
	if msgID != "" && (code == codeMsgIDExpired || code == codeMsgIDExpiredLate || code == codeMsgIDInvalid || code == codePassiveExhausted) {
		delete(payload, "msg_id")
		delete(payload, "msg_seq")
		c.anchors.retire(target, msgID)
		retry := c.call(ctx, http.MethodPost, target.messagesPath(), action, nil, payload, &out)
		if retry == nil {
			return out, nil
		}
		return out, retry
	}
	return out, err
}

// mentionName 返回 at 段的可读名称。平台的消息接口不支持在文本中真正 @ 成员,
// 只能输出 “@名称” 的文字形式; 名称未知时省略, 不向群里输出 openid。
func (c *QQBot) mentionName(groupID string, seg core.Segment) string {
	if name, _ := seg.Data["name"].(string); name != "" {
		return name
	}
	id, _ := seg.Data["qq"].(string)
	if id == "" || id == "all" {
		return ""
	}
	return c.people.nickname(groupID, id)
}

// SendMessageWithReceipt 发送消息并返回最后一条消息的平台消息 ID。
// 文本合并为一条消息; 图片、语音、视频、文件各自作为单独的富媒体消息发送。
func (c *QQBot) SendMessageWithReceipt(ctx context.Context, groupID, userID string, msg []core.Segment) (string, error) {
	target, err := newSendTarget(groupID, userID)
	if err != nil {
		return "", err
	}
	last := ""
	text := strings.Builder{}
	reference := ""
	flush := func() error {
		if strings.TrimSpace(text.String()) == "" {
			text.Reset()
			return nil
		}
		id, err := c.sendText(ctx, target, text.String(), reference)
		reference = ""
		text.Reset()
		if err != nil {
			return err
		}
		last = id
		return nil
	}
	for _, seg := range msg {
		switch seg.Type {
		case "text":
			t, _ := seg.Data["text"].(string)
			text.WriteString(t)
		case "at":
			if name := c.mentionName(target.groupID, seg); name != "" {
				text.WriteString("@" + name + " ")
			}
		case "reply":
			if id, _ := seg.Data["id"].(string); id != "" {
				reference = c.history.quoteReference(id)
			}
		case "image", "record", "video", "file":
			if err := flush(); err != nil {
				return last, err
			}
			id, err := c.sendMedia(ctx, target, seg)
			if err != nil {
				return last, err
			}
			last = id
		}
	}
	if err := flush(); err != nil {
		return last, err
	}
	if last == "" {
		return "", errors.New("消息没有可发送的内容")
	}
	return last, nil
}

func (c *QQBot) sendText(ctx context.Context, target sendTarget, text, reference string) (string, error) {
	last := ""
	for _, chunk := range core.SplitMessageChunks(text, 2000) {
		out, sent, err := c.sendChunk(ctx, target, chunk, reference)
		if err != nil {
			return last, err
		}
		reference = ""
		c.history.recordSent(target, out.ID, out.refIdx(), "assistant", c.selfID, c.botName(), sent)
		last = out.ID
	}
	return last, nil
}

// sendChunk 发送一个文本分片。带 markdown 结构时优先按 msg_type=2 发;
// 平台以权限/结构错误拒绝时, 用清理后的纯文本重发一次。
//
// 重发的序号语义: 每次尝试都重新走 postMessage, 由 anchors 按 msg_id 取下一个
// msg_seq, 所以降级重发沿用同一 msg_id 且 seq 严格递增(真机实测 seq 回退会被
// 40054005 拒绝)。被拒的请求不会产生可见消息, 因此重发不会让用户看到两条。
func (c *QQBot) sendChunk(ctx context.Context, target sendTarget, chunk, reference string) (messageResponse, string, error) {
	useMarkdown := c.markdownUsable() && hasMarkdownSyntax(chunk)
	text := chunk
	downgraded := false
	out, err := c.postMessage(ctx, target, textPayload(useMarkdown, text, reference))
	downgrade := func(ref string) (messageResponse, error) {
		code := APIErrorCode(err)
		c.disableMarkdown(code)
		useMarkdown = false
		downgraded = true
		text = plainText(chunk)
		logPrintf("[adapter] markdown 发送被拒(code=%d), 同一内容降级为纯文本重发", code)
		return c.postMessage(ctx, target, textPayload(false, text, ref))
	}
	if err != nil && useMarkdown && markdownRejected(APIErrorCode(err)) {
		out, err = downgrade(reference)
	}
	if err != nil && reference != "" {
		// 引用只影响展示, 引用目标无效不应导致整条消息发送失败。
		out, err = c.postMessage(ctx, target, textPayload(useMarkdown, text, ""))
		if err != nil && useMarkdown && markdownRejected(APIErrorCode(err)) {
			out, err = downgrade("")
		}
	}
	off, offCode := c.markdownState()
	msgType := 0
	if useMarkdown {
		msgType = 2
	}
	shape := fmt.Sprintf("msg_type=%d markdown=%v markdownOff=%v markdownOffCode=%d", msgType, useMarkdown, off, offCode)
	detail := fmt.Sprintf("%s downgraded=%v", shape, downgraded)
	c.logSendShape(shape, detail, downgraded)
	return out, text, err
}

func (r messageResponse) refIdx() string {
	if r.ExtInfo == nil {
		return ""
	}
	return r.ExtInfo.RefIdx
}

var mediaTypes = map[string]int{"image": 1, "video": 2, "record": 3, "file": 4}

// maxDirectUploadBytes 直接上传二进制数据的平台上限。
const maxDirectUploadBytes = 5 << 20

func (c *QQBot) sendMedia(ctx context.Context, target sendTarget, seg core.Segment) (string, error) {
	fileType := mediaTypes[seg.Type]
	ref, _ := seg.Data["file"].(string)
	if strings.TrimSpace(ref) == "" {
		return "", fmt.Errorf("%s 消息缺少文件", seg.Type)
	}
	name, _ := seg.Data["name"].(string)
	fileInfo, err := c.uploadMedia(ctx, target, fileType, ref, name)
	if err != nil {
		return "", err
	}
	out, err := c.postMessage(ctx, target, map[string]interface{}{
		"msg_type": 7,
		"media":    map[string]interface{}{"file_info": fileInfo},
	})
	shape := "msg_type=7 media=" + seg.Type
	c.logSendShape(shape, shape, false)
	if err != nil {
		return "", err
	}
	c.history.recordSent(target, out.ID, out.refIdx(), "assistant", c.selfID, c.botName(), "["+seg.Type+"] "+name)
	return out.ID, nil
}

type uploadResponse struct {
	FileUUID string `json:"file_uuid"`
	FileInfo string `json:"file_info"`
	TTL      int    `json:"ttl"`
}

// readMedia 读取 base64:// 数据或本机文件。
func readMedia(ref string) ([]byte, error) {
	if encoded, ok := strings.CutPrefix(ref, "base64://"); ok {
		return base64.StdEncoding.DecodeString(encoded)
	}
	if strings.Contains(ref, "://") {
		return nil, fmt.Errorf("不支持的手机文件来源: %s", ref)
	}
	return os.ReadFile(ref)
}

// validateImageData 是图片通道的本地格式闸。官方文档明确图片 file_type=1
// 只支持 png/jpg(docs/qq-realdevice-probe.md 引用的富媒体上传文档); 其他格式
// 在发请求前就明确报错, 避免平台返回一个模糊错误码后没人知道原因。
// 注意: 这个校验只用于 file_type=1。send_file 走 file_type=4, 行为不变。
func imageFormat(data []byte) string {
	if len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF {
		return "jpg"
	}
	if len(data) >= 8 && data[0] == 0x89 && data[1] == 'P' && data[2] == 'N' && data[3] == 'G' &&
		data[4] == 0x0D && data[5] == 0x0A && data[6] == 0x1A && data[7] == 0x0A {
		return "png"
	}
	return ""
}

func validateImageData(data []byte) error {
	if imageFormat(data) == "" {
		return fmt.Errorf("图片格式不支持: 仅支持 JPG/PNG")
	}
	return nil
}

func (c *QQBot) uploadMedia(ctx context.Context, target sendTarget, fileType int, ref, name string) (string, error) {
	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		var out uploadResponse
		err := c.call(ctx, http.MethodPost, target.filesPath(), "upload_media", nil,
			map[string]interface{}{"file_type": fileType, "url": ref, "srv_send_msg": false}, &out)
		return out.FileInfo, err
	}
	data, err := readMedia(ref)
	if err != nil {
		return "", err
	}
	if fileType == 1 {
		if err := validateImageData(data); err != nil {
			return "", err
		}
	}
	generatedName := name == ""
	if name == "" {
		name = mediaFileName(fileType, ref)
	}
	// mediaFileName(1, ...) 的兜底名固定是 image.png; 如果实际是 JPEG,
	// 名字与字节格式不一致, 平台可能按扩展名判格式。这里按魔数校正兜底名。
	if fileType == 1 && generatedName {
		name = "image." + imageFormat(data)
	}
	if len(data) <= maxDirectUploadBytes {
		var out uploadResponse
		err := c.call(ctx, http.MethodPost, target.filesPath(), "upload_media", nil, map[string]interface{}{
			"file_type": fileType, "file_name": name, "srv_send_msg": false,
			"file_data": base64.StdEncoding.EncodeToString(data),
		}, &out)
		return out.FileInfo, err
	}
	return c.chunkedUpload(ctx, target, fileType, name, data)
}

func mediaFileName(fileType int, ref string) string {
	if !strings.Contains(ref, "://") {
		if base := filepath.Base(ref); base != "." && base != string(filepath.Separator) {
			return base
		}
	}
	return map[int]string{1: "image.png", 2: "video.mp4", 3: "voice.mp3", 4: "file"}[fileType]
}

func (t sendTarget) uploadPreparePath() string {
	if t.groupID != "" {
		return "/v2/groups/" + pathID(t.groupID) + "/upload_prepare"
	}
	return "/v2/users/" + pathID(t.userID) + "/upload_prepare"
}

func (t sendTarget) uploadFinishPath() string {
	if t.groupID != "" {
		return "/v2/groups/" + pathID(t.groupID) + "/upload_part_finish"
	}
	return "/v2/users/" + pathID(t.userID) + "/upload_part_finish"
}

// uploadHTTPClient 向平台的预签名地址上传分片。
var uploadHTTPClient = &http.Client{Timeout: 5 * time.Minute}

func putPresigned(ctx context.Context, rawURL string, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, rawURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	resp, err := uploadHTTPClient.Do(req)
	if resp != nil {
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	}
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("分片上传失败: HTTP %d", resp.StatusCode)
	}
	return nil
}

type uploadPart struct {
	Index        int    `json:"index"`
	PresignedURL string `json:"presigned_url"`
}

type uploadPrepareResponse struct {
	UploadID  string       `json:"upload_id"`
	BlockSize string       `json:"block_size"`
	Parts     []uploadPart `json:"parts"`
}

// chunkedUpload 是平台推荐的大文件上传方式: 预上传取得分片地址, 逐片 PUT 后确认,
// 最后携带 upload_id 调用富媒体接口合并。
func (c *QQBot) chunkedUpload(ctx context.Context, target sendTarget, fileType int, name string, data []byte) (string, error) {
	fullMD5 := md5.Sum(data)
	fullSHA1 := sha1.Sum(data)
	head := data
	if len(head) > 10002432 {
		head = head[:10002432]
	}
	headMD5 := md5.Sum(head)
	var prepare uploadPrepareResponse
	err := c.call(ctx, http.MethodPost, target.uploadPreparePath(), "upload_prepare", nil, map[string]interface{}{
		"file_type": fileType, "file_size": strconv.Itoa(len(data)), "file_name": name,
		"md5": hex.EncodeToString(fullMD5[:]), "sha1": hex.EncodeToString(fullSHA1[:]),
		"md5_10m": hex.EncodeToString(headMD5[:]),
	}, &prepare)
	if err != nil {
		return "", err
	}
	blockSize, _ := strconv.Atoi(prepare.BlockSize)
	if blockSize <= 0 {
		blockSize = len(data)
	}
	for _, part := range prepare.Parts {
		start := part.Index * blockSize
		if start >= len(data) {
			break
		}
		end := start + blockSize
		if end > len(data) {
			end = len(data)
		}
		chunk := data[start:end]
		if err := putPresigned(ctx, part.PresignedURL, chunk); err != nil {
			return "", err
		}
		sum := md5.Sum(chunk)
		err := c.call(ctx, http.MethodPost, target.uploadFinishPath(), "upload_part_finish", nil, map[string]interface{}{
			"upload_id": prepare.UploadID, "part_index": part.Index,
			"block_size": strconv.Itoa(len(chunk)), "md5": hex.EncodeToString(sum[:]),
		}, nil)
		if err != nil {
			return "", err
		}
	}
	var out uploadResponse
	err = c.call(ctx, http.MethodPost, target.filesPath(), "upload_media", nil, map[string]interface{}{
		"file_type": fileType, "srv_send_msg": false, "file_name": name, "upload_id": prepare.UploadID,
	}, &out)
	return out.FileInfo, err
}

// ---- core.Sender ----

func (c *QQBot) SendGroupMsg(groupID, userID string, msg []core.Segment) error {
	_, err := c.SendMessageWithReceipt(context.Background(), groupID, userID, msg)
	return err
}

func (c *QQBot) SendPrivateMsg(userID string, msg []core.Segment) error {
	_, err := c.SendMessageWithReceipt(context.Background(), "", userID, msg)
	return err
}

// NotifyTyping 向单聊用户发送“对方正在输入...”状态，seconds 最长 60 秒。
// 官方文档: POST /v2/users/{user_openid}/messages, msg_type=6 + input_notify。
// 这里刻意不带 msg_id/msg_seq，按主动消息发送：单聊每条用户消息的被动回复
// 额度只有 4 次，若“输入中”占用一次，会把最终回复和进度播报挤出额度。
// 群聊接口不支持 msg_type=6（真机 40011021 请求参数msg_type无效）。
func (c *QQBot) NotifyTyping(ctx context.Context, userID string, seconds int) error {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return errors.New("未指定输入状态接收用户")
	}
	if seconds <= 0 {
		seconds = 60
	}
	if seconds > 60 {
		seconds = 60
	}
	payload := map[string]interface{}{
		"msg_type":     6,
		"input_notify": map[string]interface{}{"input_type": 1, "input_second": seconds},
	}
	return c.call(ctx, http.MethodPost, sendTarget{userID: userID}.messagesPath(), "send_private_typing", nil, payload, nil)
}

// ---- 文件 ----

func (c *QQBot) UploadGroupFile(groupID string, file, name string) error {
	return c.uploadAndSend(context.Background(), sendTarget{groupID: strings.TrimSpace(groupID)}, 4, file, name)
}

func (c *QQBot) UploadPrivateFile(userID string, file, name string) error {
	return c.uploadAndSend(context.Background(), sendTarget{userID: strings.TrimSpace(userID)}, 4, file, name)
}

func (c *QQBot) uploadAndSend(ctx context.Context, target sendTarget, fileType int, file, name string) error {
	if target.groupID == "" && target.userID == "" {
		return errors.New("未指定文件接收的群或用户")
	}
	if name == "" {
		name = mediaFileName(fileType, file)
	}
	fileInfo, err := c.uploadMedia(ctx, target, fileType, file, name)
	if err != nil {
		return err
	}
	_, err = c.postMessage(ctx, target, map[string]interface{}{
		"msg_type": 7, "media": map[string]interface{}{"file_info": fileInfo},
	})
	return err
}

// ---- 消息撤回与查询 ----

// DeleteMessage 撤回消息。平台只允许撤回发送后短时间内的消息; 机器人自己发送的消息
// 始终可以撤回, 普通成员的消息要求机器人为群管理员。
func (c *QQBot) DeleteMessage(groupID, userID, messageID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.deleteMessage(ctx, sendTarget{groupID: groupID, userID: userID}, messageID)
}

func (c *QQBot) deleteMessage(ctx context.Context, target sendTarget, messageID string) error {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return errors.New("缺少要撤回的消息 ID")
	}
	if target.groupID == "" && target.userID == "" {
		found, ok := c.history.targetOf(messageID)
		if !ok {
			return errors.New("未指定撤回目标, 且该消息不在近期记录中")
		}
		target = found
	}
	action := "delete_private_message"
	if target.groupID != "" {
		action = "delete_group_message"
	}
	return c.call(ctx, http.MethodDelete, target.messagesPath()+"/"+pathID(messageID), action, nil, nil, nil)
}

// GetMessage 返回近期消息。平台不提供按 ID 取消息的接口, 只能返回本机缓存过的消息。
func (c *QQBot) GetMessage(messageID string) (*core.MessageInfo, error) {
	if info, ok := c.history.get(messageID); ok {
		return &info, nil
	}
	return nil, errors.New("该消息不在近期记录中: 官方平台不支持按消息 ID 获取历史消息")
}

// RecentMessages 返回指定会话中机器人收到和发送过的近期消息, 按时间升序。
// history 是 QQBot 的命名字段而不是匿名嵌入, 所以必须显式转发; 少这一层,
// 生产环境的 Sender 就无法通过 core.MessageHistory 断言(get_chat_history 恒失败)。
func (c *QQBot) RecentMessages(scope string, limit int, before int64) []core.MessageInfo {
	return c.history.RecentMessages(scope, limit, before)
}

// ---- 自身标识 ----

func (c *QQBot) SelfID() string {
	c.selfMu.RLock()
	defer c.selfMu.RUnlock()
	return c.selfID
}

func (c *QQBot) botName() string { return "机器人" }

// SelfMemberID 返回机器人在指定群内的成员标识, 只读缓存, 不发起网络请求。
// 缓存不存在或已过期时在后台刷新, 本次可能返回空串。
func (c *QQBot) SelfMemberID(groupID string) string {
	if groupID == "" {
		return ""
	}
	c.selfMu.RLock()
	id, at := c.memberIDs[groupID], c.memberAt[groupID]
	c.selfMu.RUnlock()
	if time.Since(at) > 6*time.Hour {
		c.refreshBotState(groupID)
	}
	return id
}

// refreshBotState 每个群同一时刻只进行一次刷新。
func (c *QQBot) refreshBotState(groupID string) {
	if _, running := c.refreshIn.LoadOrStore(groupID, &atomic.Bool{}); running {
		return
	}
	defer c.refreshIn.Delete(groupID)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		state, err := c.botState(ctx, groupID)
		c.selfMu.Lock()
		c.memberAt[groupID] = time.Now()
		if err == nil {
			c.memberIDs[groupID] = state.MemberOpenid
		}
		c.selfMu.Unlock()
	}()
}

type botState struct {
	MemberOpenid   string `json:"member_openid"`
	MemberRole     string `json:"member_role"`
	AllowProactive bool   `json:"allow_proactive_msg"`
	RecvMsgSetting string `json:"recv_msg_setting"`
}

// BotGroupRole 返回机器人在群内的身份: member / admin / owner, 未知返回空串。
func (c *QQBot) BotGroupRole(groupID string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	state, err := c.botState(ctx, groupID)
	if err != nil {
		logPrintf("[adapter] 获取机器人群内状态失败: %v", err)
		return ""
	}
	c.selfMu.Lock()
	c.memberIDs[groupID] = state.MemberOpenid
	c.memberAt[groupID] = time.Now()
	c.selfMu.Unlock()
	return state.MemberRole
}

func (c *QQBot) botState(ctx context.Context, groupID string) (botState, error) {
	var state botState
	err := c.call(ctx, http.MethodGet, "/v2/groups/"+pathID(groupID)+"/bot_state", "get_bot_group_state", nil, nil, &state)
	return state, err
}

// ProactiveAllowed 返回该群是否允许机器人发送主动消息。
// 这是回投结果前的真机判定：allow_proactive_msg=false 时不尝试推送，
// 直接走记忆层降级，避免把一次必然失败的网络请求当成“已通知”。
func (c *QQBot) ProactiveAllowed(ctx context.Context, groupID string) (bool, error) {
	if groupID == "" {
		return false, fmt.Errorf("缺少群标识")
	}
	state, err := c.botState(ctx, groupID)
	if err != nil {
		return false, err
	}
	return state.AllowProactive, nil
}

// ---- 群信息与成员 ----

func (c *QQBot) GetGroupInfo(groupID string) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.groupInfo(ctx, groupID)
}

func (c *QQBot) groupInfo(ctx context.Context, groupID string) (map[string]interface{}, error) {
	var info struct {
		GroupOpenid      string   `json:"group_openid"`
		GroupName        string   `json:"group_name"`
		GroupFingerMemo  string   `json:"group_finger_memo"`
		GroupClassText   string   `json:"group_class_text"`
		GroupTags        []string `json:"group_tags"`
		GroupMemberNum   int      `json:"group_member_num"`
		UnionGroupOpenid string   `json:"union_group_openid"`
	}
	err := c.call(ctx, http.MethodGet, "/v2/groups/"+pathID(groupID)+"/info", "get_group_info", nil, nil, &info)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"group_id": info.GroupOpenid, "group_name": info.GroupName,
		"group_finger_memo": info.GroupFingerMemo, "group_member_num": info.GroupMemberNum,
		"group_class_text": info.GroupClassText, "group_tags": info.GroupTags,
		"member_count": info.GroupMemberNum,
	}, nil
}

type groupMember struct {
	MemberOpenid string `json:"member_openid"`
	Username     string `json:"username"`
	MemberRole   string `json:"member_role"`
	Bot          bool   `json:"bot"`
	JoinedAt     string `json:"joined_at"`
}

func memberRow(m groupMember) map[string]interface{} {
	joined := int64(0)
	if t, err := time.Parse(time.RFC3339, m.JoinedAt); err == nil {
		joined = t.Unix()
	}
	return map[string]interface{}{
		"user_id": m.MemberOpenid, "nickname": m.Username, "card": "",
		"role": m.MemberRole, "join_time": joined, "bot": m.Bot,
	}
}

// maxMemberPages 成员列表每页 30 条, 最多读取的页数。
const maxMemberPages = 100

func (c *QQBot) GetGroupMemberList(groupID string) ([]map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var members []map[string]interface{}
	cursor := ""
	for page := 0; page < maxMemberPages; page++ {
		query := url.Values{"cursor": []string{cursor}}
		var out struct {
			Members    []groupMember `json:"members"`
			NextCursor string        `json:"next_cursor"`
		}
		err := c.call(ctx, http.MethodGet, "/v2/groups/"+pathID(groupID)+"/members", "get_group_member_list", query, nil, &out)
		if err != nil {
			return nil, err
		}
		for _, m := range out.Members {
			members = append(members, memberRow(m))
		}
		if out.NextCursor == "" {
			return members, nil
		}
		cursor = out.NextCursor
	}
	return members, nil
}

func (c *QQBot) GetGroupMemberInfo(groupID, userID string) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	member, err := c.memberIDOf(ctx, groupID, userID)
	if err != nil {
		return nil, err
	}
	var m groupMember
	err = c.call(ctx, http.MethodGet, "/v2/groups/"+pathID(groupID)+"/members/"+pathID(member), "get_group_member_info", nil, nil, &m)
	if err != nil {
		return nil, err
	}
	row := memberRow(m)
	row["user_id"] = userID
	return row, nil
}

// memberIDOf 把用户标识转换为群管理接口使用的成员标识。事件中见过的用户按记录转换;
// 其余标识原样返回, 视为已经是成员标识。
func (c *QQBot) memberIDOf(ctx context.Context, groupID, userID string) (string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" || groupID == "" {
		return "", errors.New("缺少群或成员标识")
	}
	if member := c.people.memberID(groupID, userID); member != "" {
		return member, nil
	}
	return userID, nil
}

// ---- 群管理 ----

// maxMuteSeconds 平台允许的单次最长禁言时长(30 天)。
const maxMuteSeconds = 30 * 24 * 3600

var cst = time.FixedZone("CST", 8*3600)

// SetGroupBan 禁言成员(duration 秒, 0=解除禁言)。机器人需为群管理员, 且只能操作普通成员。
func (c *QQBot) SetGroupBan(groupID, userID string, duration int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.ban(ctx, groupID, userID, duration)
}

func (c *QQBot) ban(ctx context.Context, groupID, userID string, duration int) error {
	if duration > maxMuteSeconds {
		duration = maxMuteSeconds
	}
	member, err := c.memberIDOf(ctx, groupID, userID)
	if err != nil {
		return err
	}
	op, expire := "del", ""
	if duration > 0 {
		op = "add"
		expire = time.Now().In(cst).Add(time.Duration(duration) * time.Second).Format(time.RFC3339)
	}
	return c.call(ctx, http.MethodPost, "/v2/groups/"+pathID(groupID)+"/restrict_chat_setting", "set_group_ban", nil,
		map[string]interface{}{"members": []map[string]interface{}{{"op": op, "member_openid": member, "mute_expire_at": expire}}}, nil)
}

// SetGroupKick 移出群成员。需要群主为机器人开启「移除群成员」权限。
func (c *QQBot) SetGroupKick(groupID, userID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.kick(ctx, groupID, userID)
}

func (c *QQBot) kick(ctx context.Context, groupID, userID string) error {
	member, err := c.memberIDOf(ctx, groupID, userID)
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodPost, "/v2/groups/"+pathID(groupID)+"/batch_remove_members", "set_group_kick", nil,
		map[string]interface{}{"member_openids": []string{member}}, nil)
}

// ---- 入群申请 ----

// requestFlag 把审批所需的三个标识编码进不透明的 Flag, 供 SetGroupAddRequest 原样回传。
func requestFlag(groupID, joinRequestID, memberOpenid string) string {
	return groupID + "|" + joinRequestID + "|" + memberOpenid
}

func (c *QQBot) SetGroupAddRequest(flag string, approve bool, reason string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.approveRequest(ctx, flag, approve, reason)
}

func (c *QQBot) approveRequest(ctx context.Context, flag string, approve bool, reason string) error {
	parts := strings.Split(flag, "|")
	if len(parts) != 3 || parts[0] == "" || parts[2] == "" {
		return errors.New("入群申请标识无效")
	}
	op := "decline"
	if approve {
		op, reason = "approve", ""
	}
	body := map[string]interface{}{"op": op}
	if parts[1] != "" {
		body["join_request_id"] = parts[1]
	}
	if reason != "" {
		body["reject_reason"] = reason
	}
	return c.call(ctx, http.MethodPost, "/v2/groups/"+pathID(parts[0])+"/approval_join_request/"+pathID(parts[2]), "set_group_add_request", nil, body, nil)
}

func (c *QQBot) GetStrangerInfo(userID string) (map[string]interface{}, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return c.userInfo(ctx, userID)
}

func (c *QQBot) userInfo(ctx context.Context, userID string) (map[string]interface{}, error) {
	var info struct {
		UnionOpenid    string `json:"union_openid"`
		Username       string `json:"username"`
		Avatar         string `json:"avatar"`
		AllowProactive bool   `json:"allow_proactive_msg"`
	}
	err := c.call(ctx, http.MethodGet, "/v2/users/"+pathID(userID)+"/info", "get_user_info", nil, nil, &info)
	if err != nil {
		return nil, err
	}
	return map[string]interface{}{
		"user_id": userID, "nickname": info.Username, "avatar": info.Avatar,
		"union_openid": info.UnionOpenid, "allow_proactive_msg": info.AllowProactive,
	}, nil
}
