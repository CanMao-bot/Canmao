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
type subagentDelivery struct{ svc *Service }

func (d subagentDelivery) Deliver(ctx context.Context, t subagent.Task) subagent.Delivery {
	if d.svc == nil || d.svc.bot == nil {
		return subagent.Delivery{Error: "AI 服务未初始化，无法回投"}
	}
	pushText := formatSubagentDelivery(t, 2000)
	err := d.push(ctx, t, pushText)
	if err == nil {
		return subagent.Delivery{Pushed: true}
	}
	log.Printf("[subagent] 主动推送失败 id=%s err=%v，降级写入记忆层", t.ID, err)

	fctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	path, ferr := d.saveFallback(fctx, t)
	if ferr != nil {
		log.Printf("[subagent] 降级写记忆层失败 id=%s err=%v", t.ID, ferr)
		return subagent.Delivery{Error: err.Error() + "；降级失败: " + ferr.Error()}
	}
	log.Printf("[subagent] 已降级写入记忆层 id=%s path=%s", t.ID, path)
	return subagent.Delivery{FallbackPath: path, Error: err.Error()}
}

func (d subagentDelivery) push(ctx context.Context, t subagent.Task, text string) error {
	chunks := core.SplitMessageChunks(text, 1800)
	if len(chunks) == 0 {
		return nil
	}
	if t.Scope.Kind == "group" {
		gid := t.Scope.GroupID
		if gid == "" {
			return fmt.Errorf("缺少群标识")
		}
		if capability, ok := d.svc.bot.Sender.(core.ProactiveCapability); ok {
			allowed, err := capability.ProactiveAllowed(ctx, gid)
			if err == nil && !allowed {
				return fmt.Errorf("群未允许主动消息(allow_proactive_msg=false)")
			}
			if err != nil {
				// 查不到权限时仍然尝试一次；失败会走同一套记忆层降级。
				log.Printf("[subagent] 查询主动消息权限失败 group=%s err=%v", gid, err)
			}
		}
		for _, chunk := range chunks {
			if err := d.svc.bot.Sender.SendGroupMsg(gid, "", []core.Segment{core.TextSegment(chunk)}); err != nil {
				return err
			}
		}
		return nil
	}
	uid := t.Scope.UserID
	if uid == "" {
		return fmt.Errorf("缺少用户标识")
	}
	for _, chunk := range chunks {
		if err := d.svc.bot.Sender.SendPrivateMsg(uid, []core.Segment{core.TextSegment(chunk)}); err != nil {
			return err
		}
	}
	return nil
}

func (d subagentDelivery) saveFallback(ctx context.Context, t subagent.Task) (string, error) {
	if d.svc.notes == nil {
		return "", fmt.Errorf("记忆层未启用，无法保存降级结论")
	}
	scope := autonote.Scope{Kind: t.Scope.Kind, GroupID: t.Scope.GroupID, UserID: t.Scope.UserID}
	title := "后台子代理任务结果 " + t.ID
	if t.Status != subagent.StatusSucceeded {
		title = "后台子代理任务未成功 " + t.ID
	}
	return d.svc.notes.RecordNotice(ctx, scope, title, formatSubagentDelivery(t, 6000))
}

func formatSubagentDelivery(t subagent.Task, maxOutput int) string {
	label := "完成"
	switch t.Status {
	case subagent.StatusFailed:
		label = "失败"
	case subagent.StatusTimeout:
		label = "超时"
	case subagent.StatusCanceled:
		label = "已取消"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[后台子代理%s] %s", label, t.ID)
	if t.Task != "" {
		b.WriteString("\n任务: " + truncateRunes(t.Task, 120))
	}
	if t.Status == subagent.StatusSucceeded {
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
