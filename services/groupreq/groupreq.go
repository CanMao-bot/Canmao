// Package groupreq 入群申请管理: bot 是群管理时把入群申请发卡到群里,
// 群主/管理员/主人引用申请卡片回复同意或拒绝。
package groupreq

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/store/perm"
)

// Request 一条待审批的入群申请
type Request struct {
	ID               int       // 群内递增短编号
	UserID           string    // 申请者标识
	Nickname         string    // 申请者昵称
	Comment          string    // 验证信息/入群理由(可能含问题答案)
	Flag             string    // 审批标识(set_group_add_request 用)
	Time             time.Time // 收到时间
	MessageID        string    // actual bot request card, never a user-supplied identifier
	PreviousMessages []string
}

// adminCacheEntry bot 群管理身份缓存
type adminCacheEntry struct {
	isAdmin bool
	at      time.Time
}

const (
	pendingTTL    = 24 * time.Hour   // 待审批申请保留时长
	adminCacheTTL = 10 * time.Minute // bot 管理身份缓存时长
)

type Manager struct {
	bot        *core.Bot
	perm       *perm.Store
	mu         sync.Mutex
	pending    map[string][]*Request // groupID -> 待审批队列
	adminCache map[string]adminCacheEntry
}

func New(bot *core.Bot, permStore *perm.Store) *Manager {
	return &Manager{
		bot:        bot,
		perm:       permStore,
		pending:    make(map[string][]*Request),
		adminCache: make(map[string]adminCacheEntry),
	}
}

func (m *Manager) Name() string { return "group-request" }

func (m *Manager) Handle(ctx context.Context, bot *core.Bot, ev *core.Event) bool {
	// 入群申请事件
	if ev.Type == "request" && ev.RequestType == "group" && ev.SubType == "add" {
		return m.handleRequest(bot, ev)
	}
	// 群消息审批命令
	if ev.Type == "message" && ev.IsGroup() {
		return m.handleCommand(bot, ev)
	}
	return false
}

// handleRequest 处理入群申请: 群内发申请卡片
func (m *Manager) handleRequest(bot *core.Bot, ev *core.Event) bool {
	// 群 bot 未启用则静默忽略
	if m.perm != nil && !m.perm.BotEnabled(ev.GroupID) {
		return true
	}
	// bot 在该群须是管理/群主才能审批, 否则静默
	if !m.botIsGroupAdmin(ev.GroupID) {
		return true
	}
	reqClient, ok := bot.Sender.(core.GroupRequestClient)
	if !ok {
		return true
	}
	// 事件自带申请者昵称; 缺失时再向平台查询, 仍失败则用标识
	nickname := ev.Nickname
	if info, err := reqClient.GetStrangerInfo(ev.UserID); nickname == "" && err == nil {
		if nick, _ := info["nickname"].(string); nick != "" {
			nickname = nick
		}
	}

	m.mu.Lock()
	m.cleanupLocked(ev.GroupID)
	req := &Request{
		ID:       m.nextIDLocked(ev.GroupID),
		UserID:   ev.UserID,
		Nickname: nickname,
		Comment:  ev.Comment,
		Flag:     ev.Flag,
		Time:     time.Now(),
	}
	m.pending[ev.GroupID] = append(m.pending[ev.GroupID], req)
	m.mu.Unlock()

	// 群内发申请卡片
	card := m.renderCard(req)
	m.mu.Lock()
	messageID, err := bot.SendTracked(context.Background(), &core.Event{DetailType: "group", GroupID: ev.GroupID}, card)
	req.MessageID = messageID
	m.mu.Unlock()
	if err != nil {
		log.Printf("[groupreq] 发送申请卡片失败: %v", err)
	}
	return true
}

// handleCommand 处理群内审批命令
func (m *Manager) handleCommand(bot *core.Bot, ev *core.Event) bool {
	fields := strings.Fields(strings.TrimSpace(ev.Text()))
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "/入群申请", "/requests":
		m.mu.Lock()
		m.cleanupLocked(ev.GroupID)
		if len(m.pending[ev.GroupID]) == 0 {
			m.mu.Unlock()
			bot.Reply(ev, "暂无待审批申请")
			return true
		}
		for _, req := range m.pending[ev.GroupID] {
			id, err := bot.SendTracked(context.Background(), ev, m.renderCard(req))
			if err == nil {
				if req.MessageID != "" {
					req.PreviousMessages = append(req.PreviousMessages, req.MessageID)
				}
				req.MessageID = id
			}
		}
		m.mu.Unlock()
		return true
	case "同意", "/同意", "/approve":
		if ev.ReplyID() == "" {
			if fields[0] == "同意" {
				return false
			}
		}
		return m.handleApprove(bot, ev, fields, true)
	case "拒绝", "/拒绝", "/reject":
		if ev.ReplyID() == "" {
			if fields[0] == "拒绝" {
				return false
			}
		}
		return m.handleApprove(bot, ev, fields, false)
	}
	return false
}

// handleApprove 同意/拒绝审批
func (m *Manager) handleApprove(bot *core.Bot, ev *core.Event, fields []string, approve bool) bool {
	if ev.ReplyID() != "" {
		m.mu.Lock()
		m.cleanupLocked(ev.GroupID)
		var targetID int
		for _, req := range m.pending[ev.GroupID] {
			matches := req.MessageID == ev.ReplyID()
			for _, id := range req.PreviousMessages {
				if id == ev.ReplyID() {
					matches = true
					break
				}
			}
			if matches {
				targetID = req.ID
				break
			}
		}
		m.mu.Unlock()
		if targetID == 0 {
			return false
		}
		reason := strings.Join(fields[1:], " ")
		fields = []string{fields[0], strconv.Itoa(targetID)}
		if reason != "" {
			fields = append(fields, reason)
		}
	} else if len(fields) < 2 {
		bot.Reply(ev, "请引用入群申请卡片并@我回复「同意」或「拒绝 [理由]」，或使用 /同意 <编号>")
		return true
	}
	// Authorize only after matching the quote so other approval workflows can
	// handle their own messages, even when the speaker is not a QQ group admin.
	if !m.canApprove(bot, ev) {
		return true
	}
	id, err := strconv.Atoi(fields[1])
	if err != nil {
		bot.Reply(ev, "编号格式不对: "+fields[1])
		return true
	}
	req := m.take(ev.GroupID, id)
	if req == nil {
		bot.Reply(ev, fmt.Sprintf("未找到该编号的申请 #%d", id))
		return true
	}
	reqClient, ok := bot.Sender.(core.GroupRequestClient)
	if !ok {
		bot.Reply(ev, "当前连接不支持审批入群申请")
		return true
	}
	reason := ""
	if !approve && len(fields) > 2 {
		reason = strings.Join(fields[2:], " ")
	}
	if err := reqClient.SetGroupAddRequest(req.Flag, approve, reason); err != nil {
		// 审批失败放回队列, 可重试
		m.putBack(ev.GroupID, req)
		bot.Reply(ev, "审批失败: "+err.Error())
		return true
	}
	who := req.Nickname
	if approve {
		bot.Reply(ev, fmt.Sprintf("✅ 已同意 %s 的入群申请", who))
	} else {
		bot.Reply(ev, fmt.Sprintf("🚫 已拒绝 %s 的入群申请", who))
	}
	return true
}

// canApprove 是否可审批: 主人或该群 owner/admin
func (m *Manager) canApprove(bot *core.Bot, ev *core.Event) bool {
	if bot.Cfg.Bot.MasterID == ev.UserID || ev.Role == "owner" || ev.Role == "admin" {
		return true
	}
	ga, ok := bot.Sender.(core.GroupAdminClient)
	if !ok {
		return false
	}
	info, err := ga.GetGroupMemberInfo(ev.GroupID, ev.UserID)
	if err != nil {
		return false
	}
	role, _ := info["role"].(string)
	return role == "owner" || role == "admin"
}

// botIsGroupAdmin bot 在该群是否为管理/群主(结果缓存 10 分钟)
func (m *Manager) botIsGroupAdmin(groupID string) bool {
	m.mu.Lock()
	if e, ok := m.adminCache[groupID]; ok && time.Since(e.at) < adminCacheTTL {
		m.mu.Unlock()
		return e.isAdmin
	}
	m.mu.Unlock()

	role := ""
	if state, ok := m.bot.Sender.(core.BotRoleGetter); ok {
		role = state.BotGroupRole(groupID)
	}
	if role == "" {
		ga, ok := m.bot.Sender.(core.GroupAdminClient)
		if !ok {
			return false
		}
		if info, err := ga.GetGroupMemberInfo(groupID, m.selfMemberID(groupID)); err == nil {
			role, _ = info["role"].(string)
		}
	}
	isAdmin := role == "owner" || role == "admin"

	m.mu.Lock()
	m.adminCache[groupID] = adminCacheEntry{isAdmin: isAdmin, at: time.Now()}
	m.mu.Unlock()
	return isAdmin
}

// take 取出并移除指定编号的申请(顺带清理过期)
func (m *Manager) take(groupID string, id int) *Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cleanupLocked(groupID)
	list := m.pending[groupID]
	for i, r := range list {
		if r.ID == id {
			m.pending[groupID] = append(list[:i], list[i+1:]...)
			return r
		}
	}
	return nil
}

// putBack 审批失败时把申请放回队列尾部
func (m *Manager) putBack(groupID string, req *Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending[groupID] = append(m.pending[groupID], req)
}

// nextIDLocked 生成群内递增短编号(调用方须持锁)
func (m *Manager) nextIDLocked(groupID string) int {
	max := 0
	for _, r := range m.pending[groupID] {
		if r.ID > max {
			max = r.ID
		}
	}
	return max + 1
}

// cleanupLocked 清理超过 24h 的申请(调用方须持锁)
func (m *Manager) cleanupLocked(groupID string) {
	list := m.pending[groupID]
	keep := list[:0]
	for _, r := range list {
		if time.Since(r.Time) < pendingTTL {
			keep = append(keep, r)
		}
	}
	m.pending[groupID] = keep
}

// renderCard 渲染申请卡片
func (m *Manager) renderCard(req *Request) string {
	var b strings.Builder
	b.WriteString("📨 入群申请\n")
	b.WriteString(fmt.Sprintf("昵称: %s\n", req.Nickname))
	b.WriteString(renderComment(req.Comment))
	b.WriteString("\n群主/管理员/主人请引用本条消息并@机器人回复「同意」或「拒绝 [理由]」")
	return b.String()
}

// renderComment 渲染验证信息; 含 "问题：/答案：" 结构时拆开展示
func renderComment(comment string) string {
	comment = strings.TrimSpace(comment)
	if comment == "" {
		return "验证信息: (无)"
	}
	if qi := strings.Index(comment, "问题："); qi >= 0 {
		rest := comment[qi+len("问题："):]
		var question, answer string
		if ai := strings.Index(rest, "答案："); ai >= 0 {
			question = strings.TrimSpace(rest[:ai])
			answer = strings.TrimSpace(rest[ai+len("答案："):])
		} else {
			question = strings.TrimSpace(rest)
		}
		out := "问题: " + question
		if answer != "" {
			out += "\n答案: " + answer
		}
		return out
	}
	return "验证信息: " + comment
}

// selfMemberID 返回机器人在群内的成员标识; 适配层未知时为空串。
func (m *Manager) selfMemberID(groupID string) string {
	if getter, ok := m.bot.Sender.(core.SelfMemberGetter); ok {
		return getter.SelfMemberID(groupID)
	}
	return ""
}
