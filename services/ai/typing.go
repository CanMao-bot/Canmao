package ai

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"gobot/core"
)

const (
	typingDurationSeconds = 60
	typingRefreshInterval = 45 * time.Second
	typingSendTimeout     = 5 * time.Second
)

// typingTriggerKey 让中途发送的消息（进度/工具发言）立刻续发输入状态：
// 机器人发出一条消息后客户端会收起“对方正在输入...”，仍需继续干活时补发。
type typingTriggerKey struct{}

type typingIndicatorControl struct {
	trigger chan struct{}
}

func pingTyping(ctx context.Context) {
	control, _ := ctx.Value(typingTriggerKey{}).(*typingIndicatorControl)
	if control == nil {
		return
	}
	select {
	case control.trigger <- struct{}{}:
	default:
	}
}

// startTypingIndicator 在私聊回合执行期间向 QQ 推送“对方正在输入...”状态。
// 只在用户直接触发的普通私聊回合启用：平台只有单聊接口支持 msg_type=6；
// 群聊接口不支持，钩子轮次/自动插话轮次由系统发起且可能最终不发言，不展示。
func (s *Service) startTypingIndicator(ctx context.Context, ev *core.Event) (context.Context, func()) {
	if s == nil || s.bot == nil {
		return ctx, nil
	}
	if ev == nil || !ev.IsPrivate() || strings.TrimSpace(ev.UserID) == "" {
		return ctx, nil
	}
	if active, _ := ctx.Value(hookTurnKey{}).(bool); active {
		return ctx, nil
	}
	if active, _ := ctx.Value(interjectionTurnKey{}).(bool); active {
		return ctx, nil
	}
	notifier, ok := s.bot.Sender.(core.TypingNotifier)
	if !ok {
		return ctx, nil
	}
	userID := ev.UserID
	control := &typingIndicatorControl{trigger: make(chan struct{}, 1)}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		send := func() bool {
			sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), typingSendTimeout)
			defer cancel()
			if err := notifier.NotifyTyping(sendCtx, userID, typingDurationSeconds); err != nil {
				if ctx.Err() == nil {
					log.Printf("[ai] typing_indicator_failed: %v", err)
				}
				return false
			}
			return true
		}
		if !send() {
			return
		}
		ticker := time.NewTicker(typingRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !send() {
					return
				}
			case <-control.trigger:
				if !send() {
					return
				}
			}
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
	return context.WithValue(ctx, typingTriggerKey{}, control), stop
}
