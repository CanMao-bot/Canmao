package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gobot/core"
)

// 平台事件名
const (
	eventGroupATMessage = "GROUP_AT_MESSAGE_CREATE"
	eventGroupMessage   = "GROUP_MESSAGE_CREATE"
	eventC2CMessage     = "C2C_MESSAGE_CREATE"
)

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// ---- 被动回复锚点 ----

// anchor 是一条入站消息, 可作为被动回复的锚点。平台对同一条消息的多次回复
// 需要递增 msg_seq, 且在次数和时间上有限制。
type anchor struct {
	id  string
	at  time.Time
	seq atomic.Uint32
}

type anchorCache struct {
	mu        sync.Mutex
	byScope   map[string]*anchor // 会话 -> 最近一条入站消息
	byUser    map[string]*anchor // 会话内的某个用户 -> 该用户最近一条入站消息
	lastPrune time.Time
}

// seq 状态按 msg_id 维度记账, 每个锚点自带计数器。回收策略:
//   - 时间: 锚点超过 maxPassiveAge(55 分钟)就作废, 而平台的被动回复窗口是 60 分钟,
//     所以作废的锚点不可能再收到合法回复, 丢弃它的 seq 不会造成序号回退。
//   - 数量: 存活锚点总数硬上限 anchorHardLimit。被 flood 或长跑撑到上限时先清过期,
//     再按时间从旧到新淘汰; 被淘汰的锚点只是不再用于被动回复(降级为主动消息),
//     绝不会把过期序号重新发给同一个 msg_id。
//   - 频率: 最多每分钟整理一次, 避免每条入站事件都做全量扫描。
const (
	anchorHardLimit     = 4096
	anchorPruneInterval = time.Minute
)

func newAnchorCache() *anchorCache {
	return &anchorCache{byScope: map[string]*anchor{}, byUser: map[string]*anchor{}}
}

func userAnchorKey(scope, userID string) string { return scope + "|u|" + userID }

func (a *anchorCache) observe(scope, userID, messageID string) {
	if messageID == "" {
		return
	}
	now := time.Now()
	fresh := &anchor{id: messageID, at: now}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.byScope[scope] = fresh
	if userID != "" {
		a.byUser[userAnchorKey(scope, userID)] = fresh
	}
	a.pruneLocked(now)
}

// pruneLocked 清理过期锚点并把状态总量压在硬上限内。调用方必须持锁。
func (a *anchorCache) pruneLocked(now time.Time) {
	total := len(a.byScope) + len(a.byUser)
	if total <= anchorHardLimit && now.Sub(a.lastPrune) < anchorPruneInterval {
		return
	}
	a.lastPrune = now
	for key, item := range a.byScope {
		if now.Sub(item.at) >= maxPassiveAge {
			delete(a.byScope, key)
		}
	}
	for key, item := range a.byUser {
		if now.Sub(item.at) >= maxPassiveAge {
			delete(a.byUser, key)
		}
	}
	for len(a.byScope)+len(a.byUser) > anchorHardLimit {
		oldestKey, oldestUser := "", false
		var oldestAt time.Time
		for key, item := range a.byScope {
			if oldestKey == "" || item.at.Before(oldestAt) {
				oldestKey, oldestAt, oldestUser = key, item.at, false
			}
		}
		for key, item := range a.byUser {
			if oldestKey == "" || item.at.Before(oldestAt) {
				oldestKey, oldestAt, oldestUser = key, item.at, true
			}
		}
		if oldestKey == "" {
			break
		}
		if oldestUser {
			delete(a.byUser, oldestKey)
		} else {
			delete(a.byScope, oldestKey)
		}
	}
}

// next 返回发送时应使用的锚点消息 ID 及其下一个回复序号。
// 没有可用锚点(或锚点已过期)时返回空串, 表示应作为主动消息发送。
func (a *anchorCache) next(target sendTarget, trigger *core.Event) (string, uint32) {
	scope := target.scope()
	a.mu.Lock()
	defer a.mu.Unlock()
	var chosen *anchor
	if triggerMatches(trigger, target) {
		if current := a.byScope[scope]; current != nil && current.id == trigger.MessageID {
			chosen = current
		}
	}
	if chosen == nil && trigger != nil && target.groupID != "" && trigger.GroupID == target.groupID {
		chosen = a.byUser[userAnchorKey(scope, trigger.UserID)]
	}
	if chosen == nil {
		chosen = a.byScope[scope]
	}
	if chosen == nil || time.Since(chosen.at) >= maxPassiveAge {
		return "", 0
	}
	return chosen.id, chosen.seq.Add(1)
}

// retire 在平台告知锚点的回复额度用尽后作废该锚点, 后续发送直接作为主动消息。
func (a *anchorCache) retire(target sendTarget, messageID string) {
	scope := target.scope()
	a.mu.Lock()
	defer a.mu.Unlock()
	if item := a.byScope[scope]; item != nil && item.id == messageID {
		delete(a.byScope, scope)
	}
	prefix := scope + "|u|"
	for key, item := range a.byUser {
		if strings.HasPrefix(key, prefix) && item.id == messageID {
			delete(a.byUser, key)
		}
	}
}

func triggerMatches(ev *core.Event, target sendTarget) bool {
	if ev == nil || ev.MessageID == "" {
		return false
	}
	if target.groupID != "" {
		return ev.IsGroup() && ev.GroupID == target.groupID
	}
	return ev.IsPrivate() && ev.UserID == target.userID
}

// ---- 事件去重 ----

// recentSet 记录近期处理过的事件。平台为保证可达会重复推送同一条消息。
type recentSet struct {
	mu    sync.Mutex
	seen  map[string]time.Time
	limit int
}

func newRecentSet(limit int) *recentSet {
	return &recentSet{seen: map[string]time.Time{}, limit: limit}
}

// add 返回 false 表示该键近期已经出现过。
func (r *recentSet) add(key string) bool {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if at, ok := r.seen[key]; ok && now.Sub(at) < 10*time.Minute {
		return false
	}
	if len(r.seen) >= r.limit {
		for k, at := range r.seen {
			if now.Sub(at) >= 10*time.Minute {
				delete(r.seen, k)
			}
		}
		if len(r.seen) >= r.limit {
			r.seen = map[string]time.Time{}
		}
	}
	r.seen[key] = now
	return true
}

// ---- 成员身份 ----

type person struct {
	memberID string
	nickname string
}

// identityCache 记录群内见过的用户: 用户标识到群成员标识的对应关系及昵称。
// 事件中的用户标识用于身份与权限, 群管理接口需要成员标识。
type identityCache struct {
	mu     sync.RWMutex
	groups map[string]map[string]person
}

func newIdentityCache() *identityCache {
	return &identityCache{groups: map[string]map[string]person{}}
}

func (p *identityCache) put(groupID, userID string, u person) {
	if groupID == "" || userID == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.groups[groupID] == nil {
		p.groups[groupID] = map[string]person{}
	} else if len(p.groups[groupID]) >= 5000 {
		p.groups[groupID] = map[string]person{}
	}
	p.groups[groupID][userID] = u
}

func (p *identityCache) memberID(groupID, userID string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.groups[groupID][userID].memberID
}

func (p *identityCache) nickname(groupID, userID string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.groups[groupID][userID].nickname
}

// ---- 近期消息 ----

// historyCapacity 是近期消息缓存的总条数上限。
const historyCapacity = 20000

// historyStoredText 单条消息在缓存中保留的最大字符数。
const historyStoredText = 4000

type historyEntry struct {
	msgID  string
	refIdx string
	target sendTarget
	info   core.MessageInfo
	gone   bool
}

// messageHistory 保存机器人收到和发送过的近期消息。平台不提供按 ID 取消息
// 或聊天记录的接口, 引用查看与历史检索都依赖这份本机缓存。
type messageHistory struct {
	mu     sync.Mutex
	limit  int
	order  []*historyEntry
	byKey  map[string]*historyEntry   // 消息 ID 与引用索引 -> 记录
	scopes map[string][]*historyEntry // 会话 -> 按时间排列的记录
}

func newMessageHistory() *messageHistory {
	return &messageHistory{
		limit:  historyCapacity,
		byKey:  map[string]*historyEntry{},
		scopes: map[string][]*historyEntry{},
	}
}

func (h *messageHistory) put(target sendTarget, msgID, refIdx string, info core.MessageInfo) {
	if msgID == "" && refIdx == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var entry *historyEntry
	for _, key := range []string{msgID, refIdx} {
		if key != "" {
			if existing, ok := h.byKey[key]; ok {
				entry = existing
				break
			}
		}
	}
	scope := target.scope()
	if entry == nil {
		entry = &historyEntry{target: target}
		h.order = append(h.order, entry)
		h.trimScopeLocked(scope)
		h.scopes[scope] = append(h.scopes[scope], entry)
	}
	entry.info = info
	if msgID != "" {
		entry.msgID = msgID
		h.byKey[msgID] = entry
	}
	if refIdx != "" {
		entry.refIdx = refIdx
		h.byKey[refIdx] = entry
	}
	for len(h.order) > h.limit {
		oldest := h.order[0]
		h.order = h.order[1:]
		oldest.gone = true
		for _, key := range []string{oldest.msgID, oldest.refIdx} {
			if key != "" && h.byKey[key] == oldest {
				delete(h.byKey, key)
			}
		}
	}
}

func (h *messageHistory) trimScopeLocked(scope string) {
	entries := h.scopes[scope]
	drop := 0
	for drop < len(entries) && entries[drop].gone {
		drop++
	}
	if drop > 0 {
		h.scopes[scope] = entries[drop:]
	}
}

func (h *messageHistory) entry(key string) *historyEntry {
	if key == "" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.byKey[key]
}

func (h *messageHistory) get(messageID string) (core.MessageInfo, bool) {
	if entry := h.entry(messageID); entry != nil {
		return entry.info, true
	}
	return core.MessageInfo{}, false
}

func (h *messageHistory) targetOf(messageID string) (sendTarget, bool) {
	if entry := h.entry(messageID); entry != nil {
		return entry.target, true
	}
	return sendTarget{}, false
}

// canonicalID 把引用索引换算为对应的消息 ID(引用机器人自己的消息时两者都有记录)。
func (h *messageHistory) canonicalID(key string) string {
	if entry := h.entry(key); entry != nil && entry.msgID != "" {
		return entry.msgID
	}
	return key
}

// quoteReference 返回引用某条消息时应向平台提交的引用索引。
func (h *messageHistory) quoteReference(messageID string) string {
	if entry := h.entry(messageID); entry != nil && entry.refIdx != "" {
		return entry.refIdx
	}
	return messageID
}

func (h *messageHistory) has(key string) bool { return h.entry(key) != nil }

// RecentMessages 返回会话中最近的消息, 按时间升序排列。
func (h *messageHistory) RecentMessages(scope string, limit int, before int64) []core.MessageInfo {
	if limit <= 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []core.MessageInfo
	entries := h.scopes[scope]
	for i := len(entries) - 1; i >= 0 && len(out) < limit; i-- {
		entry := entries[i]
		if entry.gone || (before > 0 && entry.info.Time >= before) {
			continue
		}
		out = append(out, entry.info)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func clipHistoryText(text string) string {
	if r := []rune(text); len(r) > historyStoredText {
		return string(r[:historyStoredText])
	}
	return text
}

func (h *messageHistory) recordSent(target sendTarget, msgID, refIdx, role, sender, name, text string) {
	text = clipHistoryText(text)
	h.put(target, msgID, refIdx, core.MessageInfo{
		MessageID: msgID, GroupID: target.groupID, UserID: target.userID,
		Nickname: name, Role: role, Time: time.Now().Unix(),
		Message: []core.Segment{core.TextSegment(text)}, RawMessage: text,
	})
}

// ---- 入站消息 ----

type inboundUser struct {
	ID             string `json:"id"`
	Username       string `json:"username"`
	UnionOpenid    string `json:"union_openid"`
	Bot            bool   `json:"bot"`
	MemberOpenid   string `json:"member_openid"`
	MemberRole     string `json:"member_role"`
	MemberNickname string `json:"member_nickname"`
	UserOpenid     string `json:"user_openid"`
	Avatar         string `json:"avatar"`
	IsYou          bool   `json:"is_you"`
}

type inboundAttachment struct {
	URL          string `json:"url"`
	Filename     string `json:"filename"`
	Size         int64  `json:"size"`
	ContentType  string `json:"content_type"`
	VoiceWavURL  string `json:"voice_wav_url"`
	AsrReferText string `json:"asr_refer_text"`
}

type inboundElement struct {
	MsgIdx      string              `json:"msg_idx"`
	MessageType int                 `json:"message_type"`
	Content     string              `json:"content"`
	Attachments []inboundAttachment `json:"attachments"`
}

type inboundMessage struct {
	ID           string      `json:"id"`
	Author       inboundUser `json:"author"`
	Content      string      `json:"content"`
	GroupOpenid  string      `json:"group_openid"`
	GroupID      string      `json:"group_id"`
	UserOpenid   string      `json:"user_openid"`
	Timestamp    string      `json:"timestamp"`
	MessageType  int         `json:"message_type"`
	MessageScene struct {
		Ext []string `json:"ext"`
	} `json:"message_scene"`
	Attachments []inboundAttachment `json:"attachments"`
	Mentions    []inboundUser       `json:"mentions"`
	MsgElements []inboundElement    `json:"msg_elements"`
}

var mentionToken = regexp.MustCompile(`<@([A-Za-z0-9]+)>`)

func sceneExt(items []string) map[string]string {
	out := map[string]string{}
	for _, item := range items {
		if key, value, ok := strings.Cut(item, "="); ok {
			out[key] = value
		}
	}
	return out
}

func parseEventTime(value string) int64 {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.Unix()
	}
	return time.Now().Unix()
}

// inboundContentFingerprint 计算“同一条消息内容”的指纹: 会话 + 发送者 + 正文 +
// 秒级时间。合并转发的副本通常共享原始时间戳, 指纹相同即可拦住;
// 正常连发两条相同文本会落在不同秒(指纹不同), 因此不会被误杀。
// 正文为空(纯附件)或时间戳缺失/不可解析时返回空串: 宁可漏拦, 也不误杀。
func inboundContentFingerprint(kind, groupID, userID string, m inboundMessage) string {
	content := strings.TrimSpace(m.Content)
	if content == "" {
		return ""
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(m.Timestamp))
	if err != nil {
		return ""
	}
	scope := "u:" + userID
	if groupID != "" {
		scope = "g:" + groupID
	}
	sum := sha256.Sum256([]byte(kind + "\x00" + scope + "\x00" + userID + "\x00" + content + "\x00" + strconv.FormatInt(at.Unix(), 10)))
	return hex.EncodeToString(sum[:16])
}

// mentionInfo 是被 @ 成员的信息: user 是用户标识, name 是显示名,
// self 表示这条 @ 指向机器人自己。
type mentionInfo struct {
	user, name string
	self       bool
}

// mentionPiece 是正文拆分后的片段: 要么是普通文本, 要么是一个 @ 成员。
type mentionPiece struct {
	text string
	at   bool
	qq   string
	name string
}

// splitMentions 把消息正文中的 <@成员标识> 拆成文本段和 at 段, 同时生成可读的纯文本。
// at 段记录用户标识; 没有成员信息时退化为成员标识本身。
// strip 用于 GROUP_MESSAGE_CREATE: 平台没有剥掉正文里的 <@openid>, 需要自己处理 ——
// 已知成员还原成 @昵称, 指向机器人自己或未知成员的标记整块丢弃(连同其后的一个空格),
// 最终把首尾空格收掉, 避免给模型留下裸 openid 或 @机器人自己的噪声。
func splitMentions(content string, names map[string]mentionInfo, strip bool) ([]core.Segment, string) {
	if !strings.Contains(content, "<@") {
		return []core.Segment{core.TextSegment(content)}, content
	}
	var pieces []mentionPiece
	last := 0
	for _, loc := range mentionToken.FindAllStringSubmatchIndex(content, -1) {
		if pre := content[last:loc[0]]; pre != "" {
			pieces = append(pieces, mentionPiece{text: pre})
		}
		id := content[loc[2]:loc[3]]
		info, known := names[id]
		last = loc[1]
		if strip && (!known || info.self) {
			// 整块丢弃, 并吃掉标记后的一个空格, 免得剥完残留双空格。
			if last < len(content) && content[last] == ' ' {
				last++
			}
			continue
		}
		display := info.name
		if display == "" {
			display = "成员"
		}
		pieces = append(pieces, mentionPiece{text: "@" + display, at: true, qq: info.user, name: info.name})
	}
	if tail := content[last:]; tail != "" {
		pieces = append(pieces, mentionPiece{text: tail})
	}
	if strip {
		for len(pieces) > 0 && !pieces[0].at {
			pieces[0].text = strings.TrimLeft(pieces[0].text, " ")
			if pieces[0].text != "" {
				break
			}
			pieces = pieces[1:]
		}
		for len(pieces) > 0 {
			lastIdx := len(pieces) - 1
			if pieces[lastIdx].at {
				break
			}
			pieces[lastIdx].text = strings.TrimRight(pieces[lastIdx].text, " ")
			if pieces[lastIdx].text != "" {
				break
			}
			pieces = pieces[:lastIdx]
		}
	}
	var segs []core.Segment
	raw := strings.Builder{}
	for _, piece := range pieces {
		if piece.at {
			data := map[string]interface{}{"qq": piece.qq}
			if piece.name != "" {
				data["name"] = piece.name
			}
			segs = append(segs, core.Segment{Type: "at", Data: data})
		} else if piece.text != "" {
			segs = append(segs, core.TextSegment(piece.text))
		}
		raw.WriteString(piece.text)
	}
	return segs, raw.String()
}

func attachmentSegments(list []inboundAttachment) []core.Segment {
	var segs []core.Segment
	for _, a := range list {
		if a.URL == "" {
			continue
		}
		switch {
		case strings.HasPrefix(a.ContentType, "image/"):
			segs = append(segs, core.Segment{Type: "image", Data: map[string]interface{}{"file": a.URL, "url": a.URL, "name": a.Filename}})
		case a.ContentType == "voice" || a.VoiceWavURL != "":
			url := firstNonEmpty(a.VoiceWavURL, a.URL)
			segs = append(segs, core.Segment{Type: "record", Data: map[string]interface{}{"file": url, "url": url, "name": a.Filename, "text": a.AsrReferText}})
		case strings.HasPrefix(a.ContentType, "video/"):
			segs = append(segs, core.Segment{Type: "video", Data: map[string]interface{}{"file": a.URL, "url": a.URL, "name": a.Filename}})
		default:
			segs = append(segs, core.Segment{Type: "file", Data: map[string]interface{}{"file": a.URL, "url": a.URL, "name": a.Filename, "size": a.Size}})
		}
	}
	return segs
}

// inboundDropLog 记录被丢弃的入站消息: 只写消息标识与原因, 不写正文。
func inboundDropLog(kind, detail, msgID, reason string) {
	logPrintf("[adapter] inbound event=%s detail=%s msg=%s dropped=%s", kind, detail, msgID, reason)
}

// inboundLog 每条进入业务层的入站消息一行: 事件类型、群/私聊、是否 @ 到、
// 以及是否交给 AI 上下文链路。只打印标识与判定结果, 正文一律不打印(隐私)。
// 真正"是否写进上下文"由 AI 层按群开关与触发规则决定, 见 [ai] group_msg_context。
func inboundLog(kind, detail, msgID string, mentioned bool) {
	logPrintf("[adapter] inbound event=%s detail=%s msg=%s mentioned=%t context=handed_to_ai", kind, detail, msgID, mentioned)
}

// onMessageEvent 把消息事件转换为平台无关的 Event 并投递。
func (c *QQBot) onMessageEvent(kind string, raw []byte, outerID string) {
	detail := "group"
	if kind == eventC2CMessage {
		detail = "private"
	}
	var m inboundMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		logPrintf("[adapter] 消息事件解析失败: %v", err)
		inboundDropLog(kind, detail, "-", "parse_error")
		return
	}
	if m.ID == "" {
		inboundDropLog(kind, detail, "-", "missing_id")
		return
	}
	if !c.seen.add(m.ID) {
		inboundDropLog(kind, detail, m.ID, "duplicate_id")
		return
	}
	if m.Author.Bot {
		inboundDropLog(kind, detail, m.ID, "self_bot")
		return
	}
	isGroup := kind != eventC2CMessage
	groupID := ""
	if isGroup {
		groupID = firstNonEmpty(m.GroupOpenid, m.GroupID)
		if groupID == "" {
			inboundDropLog(kind, detail, m.ID, "missing_group")
			return
		}
	}
	var userID, memberID string
	if isGroup {
		userID = firstNonEmpty(m.Author.ID, m.Author.MemberOpenid)
		memberID = firstNonEmpty(m.Author.MemberOpenid, m.Author.ID)
	} else {
		userID = firstNonEmpty(m.Author.UserOpenid, m.Author.ID)
	}
	if userID == "" {
		inboundDropLog(kind, detail, m.ID, "missing_author")
		return
	}
	// 平台为保证可达会重复推送; 合并转发的副本可能拿到不同消息 ID, 只按 ID 去重
	// 拦不住。这里再用“会话 + 发送者 + 正文 + 秒级时间”的指纹兜一层。
	// 指纹包含时间, 所以同一个人先后两次发相同文本(时间不同)仍是两条。
	if fp := inboundContentFingerprint(kind, groupID, userID, m); fp != "" && !c.seen.add("fp:"+fp) {
		logPrintf("[adapter] 丢弃内容重复的入站消息: id=%s", m.ID)
		inboundDropLog(kind, detail, m.ID, "duplicate_content")
		return
	}
	nickname := firstNonEmpty(m.Author.MemberNickname, m.Author.Username)
	if isGroup {
		c.people.put(groupID, userID, person{memberID: memberID, nickname: nickname})
		c.people.put(groupID, memberID, person{memberID: memberID, nickname: nickname})
	}
	// 正文中的 <@...> 使用群成员标识; 成员信息按成员标识和用户标识都可查到。
	names := map[string]mentionInfo{}
	for _, x := range m.Mentions {
		user := firstNonEmpty(x.ID, x.MemberOpenid)
		info := mentionInfo{user: user, name: firstNonEmpty(x.MemberNickname, x.Username), self: x.IsYou}
		names[x.MemberOpenid] = info
		if x.ID != "" {
			names[x.ID] = info
		}
		if isGroup && x.MemberOpenid != "" {
			c.people.put(groupID, user, person{memberID: x.MemberOpenid, nickname: info.name})
		}
	}
	// GROUP_AT_MESSAGE_CREATE 由平台剥掉 @ 记号; GROUP_MESSAGE_CREATE 不剥,
	// 两类行为不同, 只有后者需要自己还原/丢弃正文里的 <@openid>。
	segs, rawText := splitMentions(m.Content, names, kind == eventGroupMessage)
	attachments := attachmentSegments(m.Attachments)
	segs = append(segs, attachments...)

	// 判 @ 只看 mentions[].is_you 与事件类型: mentions 可能整键缺失或为空数组,
	// 而 @ 了别人时 len(mentions) > 0, 都不能作为依据。
	mentioned := kind == eventGroupATMessage
	for _, x := range m.Mentions {
		if x.IsYou {
			mentioned = true
			break
		}
	}
	if isGroup {
		// 只维护机器人在群内的成员标识缓存(需要时后台刷新), 不参与 @ 判定。
		c.SelfMemberID(groupID)
		// 真实收到未 @ 的群消息, 是"全量群消息订阅生效"的最硬证据。
		if !mentioned && kind == eventGroupMessage {
			c.sawNonMentioned.Store(true)
		}
	}

	// 剥完只剩空白且没有附件: 没有可处理的内容, 不建 turn。
	if strings.TrimSpace(rawText) == "" && len(attachments) == 0 {
		inboundDropLog(kind, detail, m.ID, "empty_content")
		return
	}

	ext := sceneExt(m.MessageScene.Ext)
	refIdx, msgIdx := ext["ref_msg_idx"], ext["msg_idx"]
	if refIdx != "" {
		c.recordQuoted(m.MsgElements, refIdx)
		segs = append([]core.Segment{core.ReplySegment(c.history.canonicalID(refIdx))}, segs...)
	}

	ev := &core.Event{
		Type: "message", DetailType: detail, SelfID: c.SelfID(),
		UserID: userID, MemberID: memberID, GroupID: groupID,
		MessageID: m.ID, EventID: outerID,
		Message: segs, RawMessage: rawText,
		Nickname: nickname, Role: m.Author.MemberRole,
		Time: parseEventTime(m.Timestamp), Mentioned: mentioned,
	}
	target := sendTarget{groupID: groupID, userID: userID}
	c.anchors.observe(target.scope(), userID, m.ID)
	c.history.put(target, m.ID, msgIdx, core.MessageInfo{
		MessageID: m.ID, GroupID: groupID, UserID: userID,
		Nickname: nickname, Role: "user", Time: ev.Time,
		Message: segs, RawMessage: rawText,
	})
	inboundLog(kind, detail, m.ID, mentioned)
	c.emit(ev)
}

// recordQuoted 把被引用消息的内容登记到缓存。平台在引用消息里内嵌被引用的内容,
// 但不提供按索引取消息的接口, 所以引用查看依赖这里的登记。
func (c *QQBot) recordQuoted(elements []inboundElement, refIdx string) {
	if c.history.has(refIdx) {
		return
	}
	var texts []string
	var segs []core.Segment
	for _, e := range elements {
		if e.Content != "" {
			texts = append(texts, e.Content)
			segs = append(segs, core.TextSegment(e.Content))
		}
		segs = append(segs, attachmentSegments(e.Attachments)...)
	}
	if len(texts) == 0 {
		return
	}
	text := clipHistoryText(strings.Join(texts, "\n"))
	c.history.put(sendTarget{}, refIdx, "", core.MessageInfo{
		MessageID: refIdx, Role: "user", Time: time.Now().Unix(),
		Message: segs, RawMessage: text,
	})
}

// ---- 通知与申请事件 ----

type noticePayload struct {
	Timestamp      int64  `json:"timestamp"`
	GroupOpenid    string `json:"group_openid"`
	GroupID        string `json:"group_id"`
	OpMemberOpenid string `json:"op_member_openid"`
	MemberOpenid   string `json:"member_openid"`
	UserOpenid     string `json:"user_openid"`
	Openid         string `json:"openid"`
	JoinRequestID  string `json:"join_request_id"`
	Username       string `json:"username"`
	ApplyAt        string `json:"apply_at"`
	ApplySource    string `json:"apply_source"`
	InvitedBy      string `json:"invited_by"`
	VerifyInfo     struct {
		Method        string `json:"method"`
		VerifyMessage string `json:"verify_message"`
		ReviewQAList  []struct {
			Question string `json:"question"`
			Answer   string `json:"answer"`
		} `json:"review_qa_list"`
	} `json:"verify_info"`
}

// onNoticeEvent 把群与好友相关的通知转换为 Event。
func (c *QQBot) onNoticeEvent(kind string, raw []byte) {
	var p noticePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		logPrintf("[adapter] 通知事件解析失败: %v", err)
		return
	}
	var ev *core.Event
	switch kind {
	case "GROUP_ADD_ROBOT", "GROUP_DEL_ROBOT":
		notice := "bot_added"
		if kind == "GROUP_DEL_ROBOT" {
			notice = "bot_removed"
		}
		ev = &core.Event{Type: "notice", DetailType: "group", NoticeType: notice,
			SelfID: c.SelfID(), GroupID: firstNonEmpty(p.GroupOpenid, p.GroupID), OperatorID: p.OpMemberOpenid, Time: p.Timestamp}
	case "GROUP_MEMBER_ADD", "GROUP_MEMBER_REMOVE":
		notice := "group_increase"
		if kind == "GROUP_MEMBER_REMOVE" {
			notice = "group_decrease"
		}
		member := firstNonEmpty(p.MemberOpenid, p.UserOpenid)
		ev = &core.Event{Type: "notice", DetailType: "group", NoticeType: notice,
			SelfID: c.SelfID(), GroupID: firstNonEmpty(p.GroupOpenid, p.GroupID),
			UserID: firstNonEmpty(p.UserOpenid, p.MemberOpenid), MemberID: member, Time: p.Timestamp}
	case "FRIEND_ADD", "FRIEND_DEL":
		notice := "friend_add"
		if kind == "FRIEND_DEL" {
			notice = "friend_del"
		}
		ev = &core.Event{Type: "notice", DetailType: "private", NoticeType: notice,
			SelfID: c.SelfID(), UserID: p.Openid, Time: p.Timestamp}
	case "GROUP_MSG_RECEIVE", "GROUP_MSG_REJECT", "C2C_MSG_RECEIVE", "C2C_MSG_REJECT":
		// 用户或群管理员切换了「允许主动消息」开关, 只影响主动消息能否送达。
		return
	default:
		return
	}
	c.emit(ev)
}

// onJoinRequest 把入群申请转换为 Event。只有机器人为群管理员时平台才会推送。
func (c *QQBot) onJoinRequest(raw []byte) {
	var p noticePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		logPrintf("[adapter] 入群申请事件解析失败: %v", err)
		return
	}
	member := firstNonEmpty(p.MemberOpenid, p.UserOpenid)
	groupID := p.GroupOpenid
	if member == "" || groupID == "" {
		return
	}
	comment := p.VerifyInfo.VerifyMessage
	for _, qa := range p.VerifyInfo.ReviewQAList {
		comment += "\n问: " + qa.Question + "\n答: " + qa.Answer
	}
	if p.ApplySource == "invited" && p.InvitedBy != "" {
		comment += "\n(由群成员邀请)"
	}
	ev := &core.Event{
		Type: "request", RequestType: "group", SubType: "add",
		SelfID: c.SelfID(), GroupID: groupID, UserID: member, MemberID: member,
		Nickname: p.Username, Comment: strings.TrimSpace(comment),
		Flag: requestFlag(groupID, p.JoinRequestID, member), Time: parseEventTime(p.ApplyAt),
	}
	c.emit(ev)
}

// emit 投递事件; 未注册处理器时丢弃, 不让接收路径因缺少回调而中断。
func (c *QQBot) emit(ev *core.Event) {
	if c.onEvent != nil {
		c.onEvent(ev)
	}
}
