package ai

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/services/authority"
	"gobot/store/mood"
)

// MoodManager 全局心情管理与真实辱骂者记录；聊天插话由独立调度器负责。
type MoodManager struct {
	store *mood.Store
	bot   *core.Bot
	mu    sync.Mutex
	// 群消息计数 (groupID -> 计数)
	msgCount map[string]int
	// 自主管理检查间隔，与聊天插话调度独立
	interval int
	// AI 情感判断函数(由 Service 注入)
	llm func(ctx context.Context, text string) (EmotionResult, error)
	// 心情驱动的自主管理操作: 记录"惹怒 bot"的用户(groupID -> userID)
	aggressors map[string]string
	// 自主惩罚冷却 (groupID -> 上次惩罚时间)
	punishCooldown map[string]time.Time
	// 自主惩罚间隔(默认 30 分钟, 防止反复惩罚)
	punishInterval time.Duration
	// 自主惩罚开关
	punishEnabled bool
	// 心情阈值: 低于该值(0-100)视为心情极差, 触发自主惩罚
	punishMoodThreshold int
}

func NewMoodManager(st *mood.Store, bot *core.Bot, interval int) *MoodManager {
	if interval <= 0 {
		interval = 10
	}
	return &MoodManager{
		store:               st,
		bot:                 bot,
		msgCount:            map[string]int{},
		interval:            interval,
		aggressors:          map[string]string{},
		punishCooldown:      map[string]time.Time{},
		punishInterval:      30 * time.Minute,
		punishEnabled:       true,
		punishMoodThreshold: 30,
	}
}

// SetPunish 配置心情驱动的自主管理操作
func (m *MoodManager) SetPunish(enabled bool, moodThreshold int, interval time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.punishEnabled = enabled
	if moodThreshold > 0 {
		m.punishMoodThreshold = moodThreshold
	}
	if interval > 0 {
		m.punishInterval = interval
	}
}

// NoteAggressor 记录惹怒 bot 的用户(负面情绪来源)。目标只能来自真实事件的发送者。
func (m *MoodManager) NoteAggressor(groupID, userID string) {
	if userID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.aggressors == nil {
		m.aggressors = map[string]string{}
	}
	m.aggressors[groupID] = userID
}

// ClearAggressor 清除某群的惹怒记录
func (m *MoodManager) ClearAggressor(groupID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.aggressors, groupID)
}

// MaybePunishAggressor 心情极差时, 对惹怒 bot 的用户执行自主管理操作(禁言)。
// 这是 AI 自主行为, 不经过人工审批。返回 (是否执行了惩罚, 动作描述)。
func (m *MoodManager) MaybePunishAggressor(groupID string) (bool, string) {
	if !m.punishEnabled {
		return false, ""
	}
	m.mu.Lock()
	aggressor, has := m.aggressors[groupID]
	if !has || aggressor == "" {
		m.mu.Unlock()
		return false, ""
	}
	if last, ok := m.punishCooldown[groupID]; ok && time.Since(last) < m.punishInterval {
		m.mu.Unlock()
		return false, ""
	}
	m.mu.Unlock()

	st, err := m.store.Load()
	if err != nil {
		return false, ""
	}
	// 仅心情极差(低于阈值)或明确生气时才惩罚
	if st.Value > m.punishMoodThreshold && st.Emotion != "angry" {
		return false, ""
	}
	// 主人/管理员不惩罚: 即使惹 bot 生气也不能禁言他们
	if m.bot.Cfg.Bot.MasterID == aggressor {
		return false, "主人不可惩罚"
	}
	for _, a := range m.bot.Cfg.Bot.AdminIDs {
		if a == aggressor {
			return false, "管理员不可惩罚"
		}
	}
	// QQ 群主/群管理同样是受保护身份, 身份实时查询。
	if role, ok := authority.FetchGroupRole(m.bot, groupID, aggressor); ok && authority.RoleLevel(role) >= authority.LevelGroupAdmin {
		return false, "群主/管理员不可惩罚"
	}
	// 进入惩罚: 占位冷却, 防止并发/快速重复
	m.mu.Lock()
	m.punishCooldown[groupID] = time.Now()
	m.mu.Unlock()

	gac, ok := m.bot.Sender.(core.GroupAdminClient)
	if !ok {
		return false, "当前连接不支持群管理操作"
	}

	duration := 60 + rand.Intn(240)
	if err := gac.SetGroupBan(groupID, aggressor, duration); err != nil {
		m.mu.Lock()
		delete(m.punishCooldown, groupID)
		m.mu.Unlock()
		return false, "禁言失败: " + err.Error()
	}
	return true, fmt.Sprintf("心情极差, 自主禁言了惹恼我的用户 %s (%d秒)", aggressor, duration)
}

// EmotionResult AI 情感分析结果
type EmotionResult struct {
	Delta   int    `json:"delta"`   // 心情变化 -30 ~ +30
	Emotion string `json:"emotion"` // happy / neutral / sad / angry
	Reason  string `json:"reason"`  // 变化原因(中文)
}

// SetLLM 注入 AI 情感判断函数
func (m *MoodManager) SetLLM(fn func(ctx context.Context, text string) (EmotionResult, error)) {
	m.llm = fn
}

// Current 当前心情状态
func (m *MoodManager) Current() (*mood.State, error) {
	return m.store.Load()
}

// Apply 应用情绪变化, 返回新状态
func (m *MoodManager) Apply(delta int, emotion, reason string) (*mood.State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, err := m.store.Load()
	if err != nil {
		return nil, err
	}
	from := st.Value
	to := st.Value + delta
	if to < 0 {
		to = 0
	}
	if to > 100 {
		to = 100
	}
	st.Value = to
	st.Emotion = emotion
	st.Reason = reason
	st.UpdatedAt = time.Now().Unix()
	st.History = append(st.History, mood.MoodLog{From: from, To: to, Reason: reason, Time: st.UpdatedAt})
	if len(st.History) > 50 {
		st.History = st.History[len(st.History)-50:]
	}
	if err := m.store.Save(st); err != nil {
		return nil, err
	}
	log.Printf("[mood] 心情变化 %d→%d (%s): %s", from, to, emotion, reason)
	return st, nil
}

// DetectAndApply 从消息中检测情绪并应用
// 优先用 AI 判断(理解讽刺/语气), AI 不可用时回退关键词规则
func (m *MoodManager) DetectAndApply(text string) *mood.State {
	return m.DetectAndApplyContext(context.Background(), text)
}

func (m *MoodManager) DetectAndApplyContext(ctx context.Context, text string) *mood.State {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	// 排除命令/纯 CQ 码
	if strings.HasPrefix(trimmed, "/") || strings.Contains(trimmed, "[CQ:") {
		return nil
	}

	// AI 情感判断
	if m.llm != nil {
		res, err := m.llm(ctx, trimmed)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil && (res.Delta != 0 || res.Emotion != "") {
			emotion := res.Emotion
			if emotion == "" {
				emotion = "neutral"
			}
			st, aerr := m.Apply(res.Delta, emotion, res.Reason)
			if aerr == nil {
				return st
			}
		}
	}

	// 回退: 关键词规则
	return m.ruleBasedDetect(trimmed)
}

// ruleBasedDetect 关键词规则(AI 不可用时的兜底)
func (m *MoodManager) ruleBasedDetect(text string) *mood.State {
	negative := []string{"废物", "垃圾", "蠢", "滚", "傻逼", "去死", "没用", "讨厌你", "恶心", "混蛋", "笨"}
	positive := []string{"谢谢", "好棒", "厉害", "聪明", "真棒", "太好了", "喜欢你", "感谢", "不错", "优秀", "辛苦了"}
	help := []string{"帮我", "求", "麻烦你", "请你", "能不能"}

	for _, w := range negative {
		if strings.Contains(text, w) {
			st, _ := m.Apply(-15, "sad", "被用户负面评价")
			return st
		}
	}
	for _, w := range positive {
		if strings.Contains(text, w) {
			st, _ := m.Apply(10, "happy", "收到用户正面反馈")
			return st
		}
	}
	for _, w := range help {
		if strings.Contains(text, w) {
			st, _ := m.Apply(3, "happy", "被用户求助(乐于助人)")
			return st
		}
	}
	return nil
}

// CountPunishCheckpoint 仅用于既有自主管理操作的检查节奏。
func (m *MoodManager) CountPunishCheckpoint(groupID string) bool {
	m.mu.Lock()
	m.msgCount[groupID]++
	count := m.msgCount[groupID]
	if count >= m.interval {
		m.msgCount[groupID] = 0
		m.mu.Unlock()
		return true
	}
	m.mu.Unlock()
	return false
}
