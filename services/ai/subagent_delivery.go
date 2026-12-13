package ai

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"gobot/core"
	"gobot/services/autonote"
	"gobot/services/subagent"
)

// subagentDelivery 把已完成任务回投到会话；群推送前检查 allow_proactive_msg，
// 任何推送失败都降级写入对应 scope 的记忆层。
//
// 正文投递复用 deliverReply: 长结论与主回复走同一条「reports/*.md 附件 + 短摘要」
// 链路, 不再自己切成多条 1800 字纯文本刷屏。
type subagentDelivery struct{ svc *Service }

func (d subagentDelivery) Deliver(ctx context.Context, t subagent.Task) subagent.Delivery {
	if d.svc == nil || d.svc.bot == nil {
		return subagent.Delivery{Error: "AI 服务未初始化，无法回投"}
	}
	if err := d.proactiveAllowed(ctx, t); err != nil {
		return d.fallback(t, err)
	}
	if err := deliveryTargetError(t.Scope); err != nil {
		return d.fallback(t, err)
	}

	var sendErr error
	route := routeForScope(t.Scope.Kind, t.Scope.GroupID, t.Scope.UserID)
	route.failure = &sendErr
	// 回投的 ctx 没有入站事件, 工作区按任务作用域解析, 与子代理执行时同一个目录。
	runCtx := core.WithEvent(ctx, d.scopeEvent(t))
	d.svc.deliverReply(runCtx, route, formatSubagentDelivery(t, 0), func(string) string {
		return subagentDeliverySummary(t)
	})
	if sendErr != nil {
		return d.fallback(t, sendErr)
	}
	return subagent.Delivery{Pushed: true}
}

// proactiveAllowed 保留原有的群主动消息闸门: 未开启时一次都不发。
func (d subagentDelivery) proactiveAllowed(ctx context.Context, t subagent.Task) error {
	if t.Scope.Kind != "group" {
		return nil
	}
	gid := t.Scope.GroupID
	if gid == "" {
		return fmt.Errorf("缺少群标识")
	}
	capability, ok := d.svc.bot.Sender.(core.ProactiveCapability)
	if !ok {
		return nil
	}
	allowed, err := capability.ProactiveAllowed(ctx, gid)
	if err != nil {
		// 查不到权限时仍然尝试一次；失败会走同一套记忆层降级。
		log.Printf("[subagent] 查询主动消息权限失败 group=%s err=%v", gid, err)
		return nil
	}
	if !allowed {
		return fmt.Errorf("群未允许主动消息(allow_proactive_msg=false)")
	}
	return nil
}

func deliveryTargetError(scope subagent.Scope) error {
	if scope.Kind == "group" {
		if scope.GroupID == "" {
			return fmt.Errorf("缺少群标识")
		}
		return nil
	}
	if scope.UserID == "" {
		return fmt.Errorf("缺少用户标识")
	}
	return nil
}

// scopeEvent 只用于解析工作区与作用域, 不参与发送。群的 UserID 是工作区
// “真实身份”闸门的占位: 优先用发起人, 缺失时用机器人自身标识(它确实是该群成员),
// 不伪造普通用户。
func (d subagentDelivery) scopeEvent(t subagent.Task) *core.Event {
	if t.Scope.Kind == "group" {
		uid := t.ActorID
		if uid == "" {
			uid = t.Scope.UserID
		}
		if uid == "" {
			uid = d.svc.selfID()
		}
		return &core.Event{Type: "message", DetailType: "group", UserID: uid, GroupID: t.Scope.GroupID}
	}
	uid := t.Scope.UserID
	if uid == "" {
		uid = t.ActorID
	}
	return &core.Event{Type: "message", DetailType: "private", UserID: uid}
}

func (d subagentDelivery) fallback(t subagent.Task, cause error) subagent.Delivery {
	log.Printf("[subagent] 主动推送失败 id=%s err=%v，降级写入记忆层", t.ID, cause)
	fctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	path, ferr := d.saveFallback(fctx, t)
	if ferr != nil {
		log.Printf("[subagent] 降级写记忆层失败 id=%s err=%v", t.ID, ferr)
		return subagent.Delivery{Error: cause.Error() + "；降级失败: " + ferr.Error()}
	}
	log.Printf("[subagent] 已降级写入记忆层 id=%s path=%s", t.ID, path)
	return subagent.Delivery{FallbackPath: path, Error: cause.Error()}
}

func (d subagentDelivery) saveFallback(ctx context.Context, t subagent.Task) (string, error) {
	if d.svc.notes == nil {
		return "", fmt.Errorf("记忆层未启用，无法保存降级结论")
	}
	scope := autonote.Scope{Kind: t.Scope.Kind, GroupID: t.Scope.GroupID, UserID: t.Scope.UserID}
	title := "后台子代理任务结果 " + t.ID
	switch t.Status {
	case subagent.StatusSucceeded:
	case subagent.StatusPartial:
		title = "后台子代理任务部分完成 " + t.ID
	case subagent.StatusUndetermined:
		title = "后台子代理任务无法判定 " + t.ID
	default:
		title = "后台子代理任务未成功 " + t.ID
	}
	return d.svc.notes.RecordNotice(ctx, scope, title, formatSubagentDelivery(t, 6000))
}

// subagentDeliverySummary 是长结论进附件时聊天里的短摘要。结论与产出文件必须
// 留在聊天里; 完整输出在 .md 里, 不靠截断正文冒充摘要。
func subagentDeliverySummary(t subagent.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[后台子代理%s] %s", subagentTaskLabel(t), t.ID)
	if t.Verdict != subagent.GoalNotApplicable {
		b.WriteString("\n验收: " + goalVerdictLabel(t.Verdict))
		if t.VerdictDetail != "" {
			b.WriteString(" — " + truncateRunes(t.VerdictDetail, 300))
		}
	}
	switch {
	case (t.Status == subagent.StatusSucceeded || t.Status == subagent.StatusPartial || t.Status == subagent.StatusUndetermined) && t.Summary != "":
		b.WriteString("\n结论: " + truncateRunes(t.Summary, 500))
	case t.Error != "":
		b.WriteString("\n原因: " + truncateRunes(t.Error, 500))
	}
	if len(t.Files) > 0 {
		b.WriteString("\n产出文件: " + strings.Join(t.Files, ", "))
	}
	return b.String()
}

// subagentTaskLabel 把“执行完成但目标未达成”与真正成功区分开，
// 避免推送标题让人以为 goal 已经通过。
func subagentTaskLabel(t subagent.Task) string {
	switch t.Status {
	case subagent.StatusPartial:
		return "部分完成"
	case subagent.StatusUndetermined:
		return "无法判定"
	}
	if t.Status == subagent.StatusSucceeded {
		switch t.Verdict {
		case subagent.GoalFailed:
			return "未达成"
		case subagent.GoalUndetermined:
			return "无法判定"
		}
	}
	return subagentStatusLabel(t.Status)
}

func subagentStatusLabel(status subagent.Status) string {
	switch status {
	case subagent.StatusPartial:
		return "部分完成"
	case subagent.StatusUndetermined:
		return "无法判定"
	case subagent.StatusFailed:
		return "失败"
	case subagent.StatusTimeout:
		return "超时"
	case subagent.StatusCanceled:
		return "已取消"
	}
	return "完成"
}

func formatSubagentDelivery(t subagent.Task, maxOutput int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[后台子代理%s] %s", subagentTaskLabel(t), t.ID)
	if t.Task != "" {
		b.WriteString("\n任务: " + truncateRunes(t.Task, 120))
	}
	if t.Verdict != subagent.GoalNotApplicable {
		b.WriteString("\n验收: " + goalVerdictLabel(t.Verdict))
		if t.VerdictDetail != "" {
			b.WriteString(" — " + truncateRunes(t.VerdictDetail, 500))
		}
	}
	if t.Status == subagent.StatusSucceeded || t.Status == subagent.StatusPartial || t.Status == subagent.StatusUndetermined {
		if t.Summary != "" {
			b.WriteString("\n结论: " + truncateRunes(t.Summary, 500))
		}
		if t.Output != "" {
			b.WriteString("\n\n" + truncateRunes(t.Output, maxOutput))
		}
	} else if t.Error != "" {
		b.WriteString("\n原因: " + truncateRunes(t.Error, 500))
	}
	if len(t.Files) > 0 {
		b.WriteString("\n产出文件: " + strings.Join(t.Files, ", "))
	}
	return b.String()
}
