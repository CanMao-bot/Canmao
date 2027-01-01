package core

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"regexp"
	"strings"
	"sync"
)

type Sender interface {
	SendGroupMsg(groupID, userID string, msg []Segment) error
	SendPrivateMsg(userID string, msg []Segment) error
}

// TransportInfo 描述当前连接“是怎么接进来的”。由适配层按真实配置填写,
// 供运行时自述使用——不要让模型靠进程扫描猜自己的接入方式。
type TransportInfo struct {
	Kind    string // 例如 "QQ 官方机器人开放平台 SDK (botgo)"
	Sandbox bool   // 是否连接平台沙箱环境
}

// TransportDescriber 由适配层实现, 报告自己的接入事实。
type TransportDescriber interface {
	DescribeTransport() TransportInfo
}

// SendShape 是当前进程的发送能力事实: markdown 是否已降级、按钮是否真的能渲染。
// 这些状态只能由适配层按实测/记忆汇报, 不能让模型从接口清单或进程列表推断。
type SendShape struct {
	MarkdownUsable    bool   // 本进程是否还可以尝试 markdown
	MarkdownOff       bool   // 是否已因平台错误码永久降级
	MarkdownOffCode   int    // 触发降级的平台错误码
	ButtonsRenderable bool   // 按钮在客户端是否真的可见(不是 HTTP 200)
	ButtonsNote       string // 实测说明, 例如“报文 200 但端上不渲染”
}

// SendShapeReporter 由适配层实现, 报告发送形态事实。
type SendShapeReporter interface {
	DescribeSendShape() SendShape
}

// GroupIntake 是“未 @ 的群消息到底收不收得到”的程序事实。
// 它由适配层按 identify 的实际声明与会话状态填写，模型不能从接口清单推断。
// B17 真机修正: 1<<25 是群消息事件基础 intent；是否推送未 @ 消息还取决于
// 管理端「接收所有消息」开关，所以 Declared 不再表示“收得到”。
type GroupIntake struct {
	Declared bool // identify 是否声明了群消息事件 intent(1<<25)
	Ready    bool // 事件会话是否已就绪
	Received bool // 本进程是否实际收到过未 @ 的群消息(唯一的硬证据)
}

// GroupIntakeReporter 由适配层实现, 报告未 @ 群消息的接入事实。
type GroupIntakeReporter interface {
	DescribeGroupIntake() GroupIntake
}

// GroupIntakeLogging 由自己会为每条群消息记录 stored 判定的服务实现。
// core 只给"被其他服务截走"或"被策略拦下"的群消息补一行兜底日志,
// 避免出现适配层有 inbound、业务层却一行都没有的观测缺口。
type GroupIntakeLogging interface {
	LogsGroupIntake() bool
}

// ReceiptSender returns the real message ID for workflows resolved by quoting
// a bot message. Implementations must not synthesize IDs or guess the recipient.
type ReceiptSender interface {
	SendMessageWithReceipt(ctx context.Context, groupID, userID string, msg []Segment) (string, error)
}

func (b *Bot) SendTracked(ctx context.Context, ev *Event, text string) (string, error) {
	sender, ok := b.Sender.(ReceiptSender)
	if !ok {
		return "", errors.New("当前连接不支持消息回执，无法创建可引用的申请")
	}
	id, err := sender.SendMessageWithReceipt(ctx, ev.GroupID, ev.UserID, []Segment{TextSegment(text)})
	if err == nil && id == "" {
		return "", errors.New("发送申请未取得有效消息回执")
	}
	return id, err
}

// QQAPIClient exposes native platform actions. The adapter publishes the
// supported action names; unknown names are rejected without a request.
type QQAPIClient interface {
	CallQQAPI(ctx context.Context, action string, params map[string]interface{}) (json.RawMessage, error)
}

// TypingNotifier 在单聊中向用户展示“对方正在输入...”在线状态。
// 平台只有单聊消息接口支持 msg_type=6 + input_notify；群聊接口不支持。
type TypingNotifier interface {
	NotifyTyping(ctx context.Context, userID string, seconds int) error
}

// FileUploader 向群或私聊发送文件(由 adapter 实现)
type FileUploader interface {
	UploadGroupFile(groupID string, file, name string) error
	UploadPrivateFile(userID string, file, name string) error
}

// MessageInfo 消息详情。平台不提供按 ID 取消息的接口, 内容来自适配层的近期消息缓存。
type MessageInfo struct {
	MessageID  string
	GroupID    string
	UserID     string
	Nickname   string
	Role       string // user / assistant
	Time       int64
	Message    []Segment
	RawMessage string
}

// MessageGetter 按消息 ID 获取近期消息(由 adapter 实现)
type MessageGetter interface {
	GetMessage(messageID string) (*MessageInfo, error)
}

// MessageHistory 提供机器人在指定会话中收到和发送过的近期消息, 按时间升序返回。
// before 为 Unix 秒, 只返回早于该时间的消息; 平台不提供聊天记录接口。
type MessageHistory interface {
	RecentMessages(scope string, limit int, before int64) []MessageInfo
}

// ConversationScope 返回会话范围的稳定键: 群为 "g:<群标识>", 私聊为 "u:<用户标识>"。
func ConversationScope(groupID, userID string) string {
	if groupID != "" {
		return "g:" + groupID
	}
	return "u:" + userID
}

// GetMessage 按消息 ID 获取消息详情(Sender 需实现 MessageGetter)
func (b *Bot) GetMessage(messageID string) (*MessageInfo, error) {
	g, ok := b.Sender.(MessageGetter)
	if !ok {
		return nil, errors.New("当前连接不支持按消息 ID 获取消息")
	}
	return g.GetMessage(messageID)
}

// GroupInfoGetter 获取群信息能力(由 adapter 实现)
type GroupInfoGetter interface {
	GetGroupInfo(groupID string) (map[string]interface{}, error)
}

// GetGroupName 获取群名称(Sender 需实现 GroupInfoGetter), 失败返回空串
func (b *Bot) GetGroupName(groupID string) string {
	g, ok := b.Sender.(GroupInfoGetter)
	if !ok {
		return ""
	}
	info, err := g.GetGroupInfo(groupID)
	if err != nil {
		return ""
	}
	name, _ := info["group_name"].(string)
	return name
}

// GroupAdminClient 群管理能力(由 adapter 实现), 供插件桥接。
// 平台不提供的能力(设置管理员、群名片、群名、公告、全体禁言、退群)不在接口内。
type GroupAdminClient interface {
	SetGroupBan(groupID, userID string, duration int) error
	SetGroupKick(groupID, userID string) error
	GetGroupMemberList(groupID string) ([]map[string]interface{}, error)
	GetGroupMemberInfo(groupID, userID string) (map[string]interface{}, error)
}

// MessageRetractor 撤回消息: 机器人自己发送的, 或机器人为群管理员时普通成员的消息。
// 平台只允许撤回短时间内发送的消息。
type MessageRetractor interface {
	DeleteMessage(groupID, userID, messageID string) error
}

// GroupRequestClient 入群申请处理能力(由 adapter 实现)
type GroupRequestClient interface {
	SetGroupAddRequest(flag string, approve bool, reason string) error
	GetStrangerInfo(userID string) (map[string]interface{}, error)
}

// SelfMemberGetter 提供机器人自身标识。SelfID 是账号标识;
// SelfMemberID 是机器人在指定群内的成员标识, 未知时返回空串且不发起网络请求。
type SelfMemberGetter interface {
	SelfID() string
	SelfMemberID(groupID string) string
}

type Service interface {
	Name() string
	Handle(ctx context.Context, bot *Bot, ev *Event) bool
}

// ControlService 只处理唤醒运行中任务的短消息，不占普通任务的执行名额。
type ControlService interface {
	HandleControl(ctx context.Context, bot *Bot, ev *Event) bool
}

// EventPolicy applies to all services, including the fast approval/ask control path.
// Implementations must not perform network requests on this ingress path.
type EventPolicy interface{ AllowEvent(ev *Event) bool }

type Bot struct {
	Cfg      *Config
	Sender   Sender
	services []Service
	mu       sync.RWMutex
	ctx      context.Context
	cancel   context.CancelFunc
	// dispatch 背压: 限制并发处理的事件数, 防止消息洪峰(刷屏/被拉群)无限起 goroutine 打爆 LLM API
	dispatchSem  chan struct{}
	ingress      chan *Event
	dispatchOnce sync.Once
	stopped      bool
	routers      sync.WaitGroup
	workers      sync.WaitGroup
	background   sync.WaitGroup
}

// maxDispatchConcurrency 全局并发事件处理上限。
// 审批等待等长阻塞也会占用名额, 容量需留足余量(正常聊天很难同时有几十个在途事件)。
const maxDispatchConcurrency = 64

func NewBot(cfg *Config) *Bot {
	ctx, cancel := context.WithCancel(context.Background())
	return &Bot{Cfg: cfg, ctx: ctx, cancel: cancel, dispatchSem: make(chan struct{}, maxDispatchConcurrency), ingress: make(chan *Event, 1024)}
}

func (b *Bot) SetSender(s Sender) {
	b.Sender = s
}

func (b *Bot) RegisterService(s Service) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.services = append(b.services, s)
	log.Printf("[core] 已注册服务: %s", s.Name())
}

func (b *Bot) Run() {}

func (b *Bot) Shutdown() { b.mu.Lock(); b.stopped = true; b.cancel(); b.mu.Unlock() }

// GoBackground registers a bounded service worker in the bot's shutdown lifecycle.
// The caller owns queue/concurrency limits; no new worker starts after Shutdown.
func (b *Bot) GoBackground(fn func(context.Context)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped {
		return false
	}
	b.background.Add(1)
	go func() {
		defer b.background.Done()
		fn(b.ctx)
	}()
	return true
}

func (b *Bot) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() { b.routers.Wait(); b.workers.Wait(); b.background.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Bot) Dispatch(ev *Event) {
	if ev == nil {
		return
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.stopped {
		return
	}
	b.dispatchOnce.Do(func() {
		for i := 0; i < 4; i++ {
			b.routers.Add(1)
			go func() { defer b.routers.Done(); b.routeEvents() }()
		}
	})
	// 接收路径绝不等待执行名额，也不做网络请求。
	select {
	case <-b.ctx.Done():
	case b.ingress <- ev:
	default:
		log.Printf("[core] 接收队列已满，丢弃事件 id=%s", ev.MessageID)
	}
}

func (b *Bot) serviceSnapshot() []Service {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return append([]Service(nil), b.services...)
}

func (b *Bot) routeEvents() {
	for {
		select {
		case <-b.ctx.Done():
			return
		case ev := <-b.ingress:
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("[core] 控制消息处理异常: %v", r)
					}
				}()
				ctx := WithEvent(b.ctx, ev)
				if ctx.Err() != nil {
					return
				}
				for _, svc := range b.serviceSnapshot() {
					if policy, ok := svc.(EventPolicy); ok && !policy.AllowEvent(ev) {
						logGroupIntakeFallback(ev, "blocked_by_"+svc.Name())
						return
					}
				}
				for _, svc := range b.serviceSnapshot() {
					if control, ok := svc.(ControlService); ok && control.HandleControl(ctx, b, ev) {
						return
					}
				}
				select {
				case b.dispatchSem <- struct{}{}:
					b.workers.Add(1)
					go func() {
						defer b.workers.Done()
						defer func() {
							<-b.dispatchSem
							if r := recover(); r != nil {
								log.Printf("[core] 事件处理异常: %v", r)
							}
						}()
						b.dispatch(ev)
					}()
				default:
					log.Printf("[core] 执行任务已满，丢弃普通事件 id=%s", ev.MessageID)
				}
			}()
		}
	}
}

func (b *Bot) dispatch(ev *Event) {
	b.mu.RLock()
	svcs := make([]Service, len(b.services))
	copy(svcs, b.services)
	b.mu.RUnlock()

	ctx := WithEvent(b.ctx, ev)
	for _, svc := range svcs {
		if svc.Handle(ctx, b, ev) {
			// 自己会记录 group_msg_context 的服务(目前是 AI)不重复打;
			// 被社区/插件等服务截走的群消息补一行, 否则适配层有 inbound、
			// 业务层没有任何 stored 判定。
			if marker, ok := svc.(GroupIntakeLogging); !ok || !marker.LogsGroupIntake() {
				logGroupIntakeFallback(ev, "handled_by_"+svc.Name())
			}
			return
		}
	}
}

// logGroupIntakeFallback 只给群消息补兜底判定; 私聊与其他事件不刷屏。
func logGroupIntakeFallback(ev *Event, reason string) {
	if ev == nil || ev.Type != "message" || !ev.IsGroup() {
		return
	}
	log.Printf("[core] group_msg_intake group=%s mentioned=%t stored=false reason=%s", ev.GroupID, ev.Mentioned, reason)
}

// messageChunkSize 单条文本消息的字符上限。平台未公布精确上限,
// 超过时按段落拆成多条依次发送。
const messageChunkSize = 2000

// Reply 回复事件。长文本按段落拆成多条消息, 某一条失败后不再发送后续分段。
func (b *Bot) Reply(ev *Event, text string) {
	groupID := ""
	if ev.IsGroup() {
		groupID = ev.GroupID
	}
	for _, chunk := range SplitMessageChunks(text, messageChunkSize) {
		msg := b.MessageSegments(groupID, chunk)
		var err error
		if ev.IsGroup() {
			err = b.Sender.SendGroupMsg(ev.GroupID, ev.UserID, msg)
		} else {
			err = b.Sender.SendPrivateMsg(ev.UserID, msg)
		}
		if err != nil {
			log.Printf("[core] 发送消息失败: %v", err)
			return
		}
	}
}

// Only explicit mention markers are interpreted, never arbitrary CQ instructions.
// Markers: [@标识] / [@全体成员] / [@昵称(标识)].
var atMarkRe = regexp.MustCompile(`\[@\s*(?:(?i:all)|全体成员|全体|([A-Za-z0-9_-]+)|[^\[\]\r\n()（）]+[（(]([A-Za-z0-9_-]+)[）)])\s*\]`)

// parseAtSegments 将文本中的 [@标识] / [@昵称(标识)] / [@全体成员] 标记切分为 text 段和 at 段
func parseAtSegments(text string) []Segment {
	locs := atMarkRe.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return nil
	}
	segs := make([]Segment, 0, len(locs)*2+1)
	last := 0
	for _, loc := range locs {
		if pre := text[last:loc[0]]; pre != "" {
			segs = append(segs, TextSegment(pre))
		}
		id := ""
		if loc[2] >= 0 {
			id = text[loc[2]:loc[3]]
		} else if loc[4] >= 0 {
			id = text[loc[4]:loc[5]]
		}
		switch {
		case id == "":
			// Whole-group marker matched without an identifier group.
			segs = append(segs, Segment{Type: "at", Data: map[string]interface{}{"qq": "all"}})
		case id == "0":
			// "0" is never a real identifier; keep the raw text.
			segs = append(segs, TextSegment(text[loc[0]:loc[1]]))
		default:
			segs = append(segs, AtSegment(id))
		}
		last = loc[1]
	}
	if tail := text[last:]; tail != "" {
		segs = append(segs, TextSegment(tail))
	}
	return segs
}

// MessageSegments is shared by replies and immediate tools.
func (b *Bot) MessageSegments(groupID string, text string) []Segment {
	if groupID != "" && FeatureOn(b.Cfg.Features.AtSend) {
		if segs := parseAtSegments(text); len(segs) > 0 {
			return segs
		}
	}
	return []Segment{TextSegment(text)}
}

// SplitMessageChunks 按内容把长文本分段: 优先按空行段落分, 段落过长再按行切。
// 超过 limit 的单行按字符硬切。空白文本不产生分段。
func SplitMessageChunks(text string, limit int) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	if limit <= 0 || len([]rune(text)) <= limit {
		return []string{text}
	}
	var chunks []string
	for _, p := range splitParagraphs(text) {
		if len([]rune(p)) <= limit {
			chunks = append(chunks, p)
			continue
		}
		// 段落过长: 按行再分
		cur := ""
		flush := func() {
			if cur != "" {
				chunks = append(chunks, cur)
				cur = ""
			}
		}
		for _, line := range strings.Split(p, "\n") {
			if len([]rune(line)) > limit {
				// 单行超限: 按字符硬切
				if cur != "" {
					if len([]rune(cur))+1 <= limit {
						cur += "\n"
					}
					flush()
				}
				runes := []rune(line)
				for len(runes) > limit {
					chunks = append(chunks, string(runes[:limit]))
					runes = runes[limit:]
				}
				cur = string(runes)
				continue
			}
			if len([]rune(cur))+len([]rune(line))+1 > limit && cur != "" {
				flush()
			}
			if cur != "" {
				cur += "\n"
			}
			cur += line
		}
		flush()
	}
	return chunks
}

// splitParagraphs 按空行将文本切分为段落, 保留空行结构
func splitParagraphs(text string) []string {
	blocks := strings.Split(text, "\n\n")
	// 合并过小段落(避免产生大量碎片)
	var out []string
	for _, b := range blocks {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		out = append(out, b)
	}
	// 若整体不超长且段数不多, 直接作为一段
	if len(out) == 1 || len([]rune(text)) <= messageChunkSize {
		return out
	}
	return out
}

func (b *Bot) IsCommand(ev *Event, name string) bool {
	t := strings.TrimSpace(ev.Text())
	prefix := b.Cfg.Bot.Prefix
	return strings.HasPrefix(t, prefix+name)
}

func (b *Bot) CommandArgs(ev *Event, name string) string {
	t := strings.TrimSpace(ev.Text())
	prefix := b.Cfg.Bot.Prefix
	if !strings.HasPrefix(t, prefix+name) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(t, prefix+name))
}

// BotRoleGetter 提供机器人在群内的身份: member / admin / owner, 未知返回空串。
type BotRoleGetter interface {
	BotGroupRole(groupID string) string
}

// ProactiveCapability 提供群主动消息可用性。平台事实：GET /v2/groups/{id}/bot_state
// 的 allow_proactive_msg 才是能否主动推送的依据，不能靠事件类型猜测。
type ProactiveCapability interface {
	ProactiveAllowed(ctx context.Context, groupID string) (bool, error)
}
