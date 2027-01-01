package ai

import (
	"fmt"
	"log"
	"strings"
	"time"
)

// botLocation 返回 bot.timezone_name 对应的时区。
// 配置在启动时已校验；这里仍保留兜底，避免手工构造 Service 的测试或插件路径 panic。
func (s *Service) botLocation() *time.Location {
	if s != nil && s.cfg != nil {
		loc, err := s.cfg.BotLocation()
		if err == nil {
			return loc
		}
		log.Printf("[ai] WARN bot.timezone_name 无效，回退北京时间: %v", err)
	}
	return time.FixedZone("Asia/Shanghai", 8*3600)
}

// currentTime 是注入提示词与格式化历史时间的唯一“现在”。
// s.now 可在测试中固定，保证断言不依赖运行机器的本地时区。
func (s *Service) currentTime() time.Time {
	t := time.Now()
	if s.now != nil {
		t = s.now()
	}
	return t.In(s.botLocation())
}

func (s *Service) timezoneName() string {
	if s != nil && s.cfg != nil {
		if name := strings.TrimSpace(s.cfg.Bot.TimezoneName); name != "" {
			return name
		}
	}
	return "Asia/Shanghai"
}

// timezoneLabel 把默认时区写成用户能直接理解的“北京时间”，其他时区保留 IANA 名称。
func (s *Service) timezoneLabel() string {
	name := s.timezoneName()
	if name == "Asia/Shanghai" {
		return "北京时间（Asia/Shanghai）"
	}
	return name
}

// currentTimeBlock 是每轮附在历史之后的动态块，供模型回答时间问题。
//
// 两个刻意的选择:
//  1. 位置在历史之后(context.go buildContextMessages): 历史是隐式前缀缓存的主体，
//     动态内容放在它之前会让历史整体后移，一个 token 都命中不到。
//  2. 分钟粒度: 秒级对"现在几点/刚才"没有意义，却会让同一分钟内的两次调用
//     也产生分歧。分钟既够用，又把无谓的缓存断点降到最低。
func (s *Service) currentTimeBlock() string {
	now := s.currentTime()
	return fmt.Sprintf("=== 当前时间 ===\n%s：%s（%s）\n向用户提到时间时一律使用该时区表述和计算，不要换算成服务器本地时区；用户明确要求其他时区时除外。",
		s.timezoneLabel(), now.Format("2006-01-02 15:04"), utcOffsetLabel(now))
}

func utcOffsetLabel(t time.Time) string {
	_, offset := t.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	return fmt.Sprintf("UTC%s%02d:%02d", sign, offset/3600, (offset%3600)/60)
}

// displayTime 把 Unix 秒转成当前 bot 时区的人类可读时间。
func (s *Service) displayTime(unix int64) string {
	return time.Unix(unix, 0).In(s.botLocation()).Format("2006-01-02 15:04")
}

func (s *Service) displayTimeSeconds(unix int64) string {
	return time.Unix(unix, 0).In(s.botLocation()).Format("2006-01-02 15:04:05")
}
