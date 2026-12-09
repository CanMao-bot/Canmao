package ai

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"gobot/core"
)

const (
	reportDefaultRunes = 500
	reportMaxLines     = 20
	reportSlugMaxRunes = 24
)

// needsReportFile 沿用 B6 的体感阈值: 超过约一屏(500 字或 20 行)就写文件。
// ai.report_file_threshold 可以调字符阈值, 行阈值保持 20。
func needsReportFile(cfg *core.AIConfig, text string) bool {
	limit := reportDefaultRunes
	if cfg != nil && cfg.ReportFileThreshold > 0 {
		limit = cfg.ReportFileThreshold
	}
	if len([]rune(text)) > limit {
		return true
	}
	return strings.Count(text, "\n")+1 > reportMaxLines
}

func reportExtension(cfg *core.AIConfig) string {
	if cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.ReportFileExt), "txt") {
		return "txt"
	}
	return "md"
}

// writeReportFile 把完整汇报写进工作区 reports/。文件名是
// <时间>-<slug>.<md|txt>; 用排他创建, 重名时追加序号, 不覆盖已有报告。
func writeReportFile(dir, content, ext string, now time.Time) (string, string, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", "", fmt.Errorf("报告目录不能是符号链接")
	}
	base := now.Format("20060102-150405") + "-" + reportSlug(content)
	for i := 0; i < 20; i++ {
		name := base + "." + ext
		if i > 0 {
			name = fmt.Sprintf("%s-%d.%s", base, i+1, ext)
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		_, writeErr := f.WriteString(content)
		closeErr := f.Close()
		if writeErr != nil {
			_ = os.Remove(path)
			return "", "", writeErr
		}
		if closeErr != nil {
			return "", "", closeErr
		}
		return path, name, nil
	}
	return "", "", fmt.Errorf("报告文件名重复过多")
}

// reportSlug 取正文第一行有效文字作为文件名。只保留字母、数字与中文,
// 其余字符折叠为连字符, 避免路径分隔符和 markdown 符号进文件名。
func reportSlug(text string) string {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var b strings.Builder
		lastHyphen := false
		runes := 0
		for _, r := range line {
			if slugRune(r) {
				b.WriteRune(r)
				lastHyphen = false
				runes++
				if runes >= reportSlugMaxRunes {
					break
				}
				continue
			}
			if !lastHyphen && b.Len() > 0 {
				b.WriteByte('-')
				lastHyphen = true
			}
		}
		slug := strings.Trim(b.String(), "-")
		if slug != "" {
			return slug
		}
	}
	return "report"
}

// shortConclusion 只保留前三条非空结论行, 每行最多 120 字。
// 完整正文已经在文件里, 聊天里不再刷屏。
func shortConclusion(text string, maxLines int) string {
	if maxLines <= 0 {
		maxLines = 3
	}
	lines := make([]string, 0, maxLines)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines = append(lines, cutRunes(line, 120))
		if len(lines) >= maxLines {
			break
		}
	}
	if len(lines) == 0 {
		return "已完成"
	}
	return strings.Join(lines, "\n")
}

// deliverFinalReply 发送最终汇报。超过阈值时写工作区文件并走现有上传链路。
// 附件失败时降级为“摘要 + 本地路径”，同时打 WARN 并写入记忆, 内容不会消失。
// 返回实际发送到聊天的正文, 供上层记录最近消息。
func (s *Service) deliverFinalReply(ctx context.Context, ev *core.Event, reply string) string {
	reply = strings.TrimSpace(reply)
	if reply == "" {
		return ""
	}
	// 发送边界兜底: 工具执行记录不是给用户看的正文。只删日志行;
	// 若整条回复都是日志, 就当作没有值得说的事, 不发送。
	if cleaned := stripToolLogLines(reply); cleaned != reply {
		log.Printf("[ai] final_reply_tool_log_stripped")
		reply = cleaned
	}
	if reply == "" {
		return ""
	}
	if qqAlreadySent(ctx, ev, reply) {
		return ""
	}
	if !needsReportFile(&s.cfg.AI, reply) {
		s.bot.Reply(ev, reply)
		return reply
	}

	// 工作区不可用时没有约定目录。宁可降级为完整聊天正文, 也不静默丢内容。
	if s.workspaces == nil {
		log.Printf("[ai] WARN report_workspace_unavailable: 完整回复改为聊天正文发送")
		s.bot.Reply(ev, reply)
		return reply
	}
	dir, err := s.workspaces.Directory(ctx)
	if err != nil {
		log.Printf("[ai] WARN report_workspace_unavailable: %v", err)
		s.bot.Reply(ev, reply)
		return reply
	}
	path, name, err := writeReportFile(filepath.Join(dir, "reports"), reply, reportExtension(&s.cfg.AI), s.currentTime())
	if err != nil {
		log.Printf("[ai] WARN report_file_write_failed: %v", err)
		s.bot.Reply(ev, reply)
		return reply
	}

	summary := shortConclusion(reply, 3)
	if err := s.uploadReport(ev, path, name); err != nil {
		reportAttachmentWarn(name, path, err)
		fallback := summary + "\n附件发送失败，完整报告已保存: " + path
		s.sendReportText(ctx, ev, fallback)
		s.rememberReportFailure(ctx, ev, path, err)
		return fallback
	}

	text := summary + "\n完整报告见附件: " + name
	s.sendReportText(ctx, ev, text)
	return text
}

func (s *Service) uploadReport(ev *core.Event, path, name string) error {
	uploader, ok := s.bot.Sender.(core.FileUploader)
	if !ok {
		return fmt.Errorf("当前连接不支持文件上传")
	}
	if ev.IsGroup() {
		return uploader.UploadGroupFile(ev.GroupID, path, name)
	}
	return uploader.UploadPrivateFile(ev.UserID, path, name)
}

func (s *Service) sendReportText(ctx context.Context, ev *core.Event, text string) {
	target, err := qqMessageTargetFor(ev, nil)
	if err != nil {
		log.Printf("[ai] WARN report_text_delivery_failed: %v", err)
		return
	}
	if _, err := s.sendQQMessage(ctx, target, text); err != nil {
		log.Printf("[ai] WARN report_text_delivery_failed: %v", err)
	}
}

func (s *Service) rememberReportFailure(ctx context.Context, ev *core.Event, path string, cause error) {
	if s.memory == nil {
		return
	}
	scope, gid, uid := memoryScope(ev)
	content := fmt.Sprintf("报告文件已保存但附件发送失败: %s (%v)", path, cause)
	if err := s.memory.SaveFact(ctx, scope, gid, uid, content, "report:last_failure", ev.MessageID); err != nil {
		log.Printf("[ai] WARN report_memory_save_failed: %v", err)
	}
}

// reportAttachmentWarn 统一记录附件失败的 WARN，便于演练时 grep。
func reportAttachmentWarn(name, path string, err error) {
	log.Printf("[ai] WARN report_attachment_failed name=%s path=%s err=%v", name, path, err)
}

// slugRune 保留字母、数字与中日韩文字，其余转连字符；用于报告文件名。
func slugRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}
