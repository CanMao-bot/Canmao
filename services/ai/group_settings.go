package ai

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"gobot/core"
	"gobot/store/perm"
)

type groupAIGuardKey struct{}

func (s *Service) checkRunGroupAI(ctx context.Context) error {
	if active, _ := ctx.Value(groupAIGuardKey{}).(bool); !active {
		return nil
	}
	ev := core.EventFrom(ctx)
	if ev == nil || !s.groupAIEnabled(ev.GroupID) {
		return errors.New("本群 AI 已关闭或主人授权已失效")
	}
	return nil
}

func (s *Service) groupAISettings(gid string) (perm.GroupAISettings, error) {
	g, err := s.perm.GroupAI(gid)
	owner := s.cfg.Bot.MasterID
	if owner == "" || g.EnabledBy != owner {
		g.Enabled = false
	}
	return g, err
}
func (s *Service) groupAIEnabled(gid string) bool {
	g, err := s.groupAISettings(gid)
	return err == nil && g.Enabled && s.perm.BotEnabled(gid)
}
func (s *Service) groupTriggers(g perm.GroupAISettings) (bool, float64) {
	mention := s.cfg.AI.MentionOnly
	p := 1.0
	if s.cfg.AI.ReplyProbability != nil {
		p = *s.cfg.AI.ReplyProbability
	}
	if g.MentionOnly != nil {
		mention = *g.MentionOnly
	}
	if g.ReplyProbability != nil {
		p = *g.ReplyProbability
	}
	return mention, p
}

// globalGroupAISettingsText 在私聊展示全局默认群 AI 设置；群内开关和触发器
// 只能由群主/超管/主人在目标群操作，但查看全局默认设置不应在私聊报错。
func (s *Service) globalGroupAISettingsText(usage string) string {
	mention := s.cfg.AI.MentionOnly
	p := 1.0
	if s.cfg.AI.ReplyProbability != nil {
		p = *s.cfg.AI.ReplyProbability
	}
	model := "未配置（主人在私聊用 /provider、/model 配置）"
	if s.HasDefaultModel() {
		if pv, err := s.models.CurrentProvider(); err == nil && pv != nil {
			model = pv.Model + "（提供商 " + pv.Name + "）"
		} else {
			model = s.models.Current()
		}
	}
	proactive := "关闭"
	if s.cfg.Mood.Enabled && s.cfg.Mood.Proactive {
		proactive = "开启"
	}
	return fmt.Sprintf("当前为私聊，不绑定任何群。\n全局群 AI 默认设置：\n仅@触发：%v\n普通消息回复概率：%g\n主动插话：%s\n默认模型：%s\n\n群内设置（需在目标群由群主/超管/主人操作）：\n%s",
		mention, p, proactive, model, usage)
}

func (s *Service) handleGroupAICommand(bot *core.Bot, ev *core.Event, arg string) bool {
	f := strings.Fields(arg)
	cmd := "settings"
	if len(f) > 0 {
		cmd = f[0]
	}
	usage := "群 AI 独立设置（群主/超管/主人可修改）\n/ai on 开启本群 AI\n/ai off 关闭本群 AI\n/ai mention on|off 仅@触发\n/ai probability 0到1 普通消息回复概率\n/ai reset 恢复全局触发配置\n/ai settings 或 /ai status 查看设置"
	if !ev.IsGroup() {
		if cmd == "settings" || cmd == "status" || cmd == "" {
			bot.Reply(ev, s.globalGroupAISettingsText(usage))
			return true
		}
		bot.Reply(ev, "群 AI 的开关与触发设置只能在目标群内修改（需群主/超管/主人）。\n"+s.globalGroupAISettingsText(usage))
		return true
	}
	if cmd == "settings" || cmd == "status" {
		g, err := s.groupAISettings(ev.GroupID)
		if err != nil {
			bot.Reply(ev, "读取群 AI 设置失败")
			return true
		}
		mention, p := s.groupTriggers(g)
		state := "关闭"
		if g.Enabled {
			state = "开启"
		}
		ready := "未配置，请主人私聊 /provider、/model"
		if s.HasDefaultModel() {
			ready = "已配置"
		}
		bot.Reply(ev, fmt.Sprintf("本群 AI：%s（群主/超管/主人可开关）\n仅@触发：%v\n普通消息回复概率：%g\n模型：%s\n开启 bot 与群娱不会开启 AI。\n%s", state, mention, p, ready, usage))
		return true
	}
	// Ignore caller flags and message claims: only the actual sender's live
	// identity counts. QQ group owners are promoted to super by authority.
	if ev.UserID == "" || s.levelOf(bot, ev, bot.Cfg.Bot.MasterID == ev.UserID) < levelSuper {
		if !core.FeatureOn(s.cfg.Features.SilentDeny) {
			bot.Reply(ev, "仅群主/超管/主人可修改群 AI 设置")
		}
		return true
	}
	if bot.Cfg.Bot.MasterID == "" {
		bot.Reply(ev, "主人配置无效")
		return true
	}
	patch := perm.GroupAIPatch{}
	reply := "已更新本群 AI 设置"
	value := len(f) == 2
	switch cmd {
	case "on", "开":
		if len(f) != 1 {
			bot.Reply(ev, usage)
			return true
		}
		if !s.HasDefaultModel() {
			bot.Reply(ev, "群 AI 尚未开启：请主人先私聊用 /provider 配置提供商、用 /model 选择模型，再回本群发送 /ai on")
			return true
		}
		v := true
		patch.Enabled = &v
		reply = "已开启本群 AI；使用 /ai settings 查看触发设置"
	case "off", "关":
		if len(f) != 1 {
			bot.Reply(ev, usage)
			return true
		}
		v := false
		patch.Enabled = &v
		reply = "已关闭本群 AI"
	case "mention":
		if !value || (f[1] != "on" && f[1] != "off") {
			bot.Reply(ev, usage)
			return true
		}
		v := f[1] == "on"
		patch.MentionOnly = &v
	case "probability":
		if !value {
			bot.Reply(ev, usage)
			return true
		}
		v, e := strconv.ParseFloat(f[1], 64)
		if e != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1 {
			bot.Reply(ev, "回复概率须为0到1之间的数值，例如 /ai probability 0.1")
			return true
		}
		patch.ReplyProbability = &v
	case "reset":
		if len(f) != 1 {
			bot.Reply(ev, usage)
			return true
		}
		patch.ResetTriggers = true
		reply = "已恢复全局触发设置，AI 开关保持不变"
	default:
		bot.Reply(ev, usage)
		return true
	}
	// 审计记录真实操作者; enabled_by 仍绑定配置中的主人, 保持原有
	// "主人变更后旧授权自动失效" 的语义。
	if err := s.perm.ConfigureGroupAIAs(ev.GroupID, ev.UserID, bot.Cfg.Bot.MasterID, patch); err != nil {
		bot.Reply(ev, "保存群 AI 设置失败："+err.Error())
		return true
	}
	if patch.Enabled != nil && !*patch.Enabled && s.interjections != nil {
		s.interjections.botSpoke(ev.GroupID) // Cancel drafts immediately, including off/on races.
	}
	bot.Reply(ev, reply)
	return true
}
