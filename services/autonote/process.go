package autonote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"gobot/core"
	"os"
	"path"
	"strings"
	"time"
	"unicode"

	"gobot/store/memfile"
)

// errDuplicate 表示同样的对话片段已经产出过笔记（崩溃重放/队列重复）。
var errDuplicate = fmt.Errorf("重复的对话片段")

// Process 是自动与人工共用的蒸馏主体。水位、跳过、重试、写文件都在这里。
func (s *Service) Process(ctx context.Context, req Request) (*Result, error) {
	ctx = core.WithUsageSession(ctx, req.SessionID)
	res := &Result{}
	key := fmt.Sprintf("%s#%d", req.Scope.Key(), req.SessionID)
	lock := s.sessionLock(key)
	lock.Lock()
	defer lock.Unlock()

	seq, digest, _ := s.marks.Get(key)
	pending, resync := pendingSince(req.Messages, seq, digest)
	if resync {
		// 历史被压缩/改写，无法安全定位旧水位：从当前末尾重新对齐，宁可少记
		// 一段也不重复产出。
		s.advance(key, req.Messages)
		res.Skipped, res.Reason = true, "history_compacted"
		s.debugf("resync sess=%d seq=%d msgs=%d", req.SessionID, seq, len(req.Messages))
		return res, nil
	}
	if len(pending) == 0 {
		res.Skipped, res.Reason = true, "no_new_messages"
		return res, nil
	}
	if !req.Manual && countUserTurns(pending) < s.cfg.Interval {
		res.Skipped, res.Reason = true, "below_interval"
		return res, nil
	}
	if s.model == nil {
		return nil, fmt.Errorf("自动笔记模型未配置")
	}

	capped, truncated := capMessages(pending, s.cfg.MaxMessages, s.cfg.MaxRunes)
	if truncated {
		s.warnf("input_truncated sess=%d kept=%d/%d", req.SessionID, len(capped), len(pending))
	}
	if worth, reason := worthRecording(capped); !worth {
		s.advance(key, req.Messages)
		res.Skipped, res.Reason = true, reason
		s.debugf("not_worth sess=%d reason=%s", req.SessionID, reason)
		return res, nil
	}

	transcript := renderTranscript(capped)
	sum := sha256.Sum256([]byte(transcript))
	srcDigest := hex.EncodeToString(sum[:])
	day := s.dayOf(capped) // 用最后一条消息的日期归类
	if s.hasDigest(ctx, req.Scope, day, srcDigest) {
		s.advance(key, req.Messages)
		res.Skipped, res.Reason = true, "duplicate"
		return res, nil
	}

	var draft *Draft
	var lastErr error
	for attempt := 0; attempt <= s.cfg.Retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		res.Attempts = attempt + 1
		raw, err := s.model.Complete(ctx, distillSystemPrompt, distillUserPrompt(transcript))
		if err != nil {
			lastErr = err
			s.warnf("model_error sess=%d attempt=%d err=%v", req.SessionID, res.Attempts, err)
			continue
		}
		draft, err = parseDraft(raw)
		if err != nil {
			lastErr = err
			s.warnf("parse_error sess=%d attempt=%d err=%v", req.SessionID, res.Attempts, err)
			continue
		}
		lastErr = nil
		break
	}
	if lastErr != nil || draft == nil {
		// 重试到上限：放弃这一段并推进水位，避免每来一条消息就重复烧额度。
		s.advance(key, req.Messages)
		return res, fmt.Errorf("蒸馏失败(已重试 %d 次): %w", s.cfg.Retries, lastErr)
	}
	if draft.Skip {
		s.advance(key, req.Messages)
		res.Skipped, res.Reason = true, "model_skip:"+strings.TrimSpace(draft.Reason)
		return res, nil
	}

	notePath, indexLine, err := s.writeNote(ctx, req.Scope, day, draft, srcDigest)
	if err == errDuplicate {
		s.advance(key, req.Messages)
		res.Skipped, res.Reason = true, "duplicate"
		return res, nil
	}
	if err != nil {
		// 落盘失败不推进水位：内容不丢，下一轮会重试（磁盘错误是异常态）。
		return nil, err
	}
	s.advance(key, req.Messages)
	res.Wrote, res.Path, res.Index = true, notePath, indexLine
	return res, nil
}

// pendingSince 返回尚未处理的消息。水位对不上时先尝试在历史里找到那条
// 消息（压缩通常保留最近消息），找不到才判定需要重新对齐。
func pendingSince(msgs []Message, seq int, digest string) ([]Message, bool) {
	if seq <= 0 {
		return msgs, false
	}
	if seq > len(msgs) {
		return nil, true
	}
	if digest == "" || messageDigest(msgs[seq-1]) == digest {
		return msgs[seq:], false
	}
	for j := len(msgs) - 1; j >= 0; j-- {
		if messageDigest(msgs[j]) == digest {
			return msgs[j+1:], false
		}
	}
	return nil, true
}

func (s *Service) advance(key string, msgs []Message) {
	seq := len(msgs)
	digest := ""
	if seq > 0 {
		digest = messageDigest(msgs[seq-1])
	}
	if err := s.marks.Put(key, seq, digest); err != nil {
		s.warnf("watermark_save key=%s err=%v", key, err)
	}
}

func messageDigest(m Message) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", m.Role, m.Time, m.Content)))
	return hex.EncodeToString(sum[:8])
}

func countUserTurns(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "user" {
			n++
		}
	}
	return n
}

func (s *Service) dayOf(msgs []Message) string {
	at := s.now()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Time > 0 {
			at = time.Unix(msgs[i].Time, 0)
			break
		}
	}
	return at.Format("2006-01-02")
}

// hasDigest 检查同一天是否已经写过同样内容的笔记（崩溃重放时的幂等兜底）。
func (s *Service) hasDigest(ctx context.Context, scope Scope, day, digest string) bool {
	fs, err := s.fsFor(scope.Key())
	if err != nil {
		return false
	}
	docs, err := fs.ListByDay(ctx, day)
	if err != nil {
		return false
	}
	for _, doc := range docs {
		if v, ok := doc.Frontmatter.Extra["source_digest"].(string); ok && v == digest {
			return true
		}
	}
	return false
}

func (s *Service) writeNote(ctx context.Context, scope Scope, day string, d *Draft, srcDigest string) (string, string, error) {
	fs, err := s.fsFor(scope.Key())
	if err != nil {
		return "", "", err
	}
	title := clampRunes(redact(strings.TrimSpace(d.Title)), 80)
	body := strings.TrimSpace(redact(d.Body))
	if title == "" || body == "" {
		return "", "", fmt.Errorf("蒸馏结果缺少标题或正文")
	}
	if len([]rune(body)) > maxBodyRunes {
		body = string([]rune(body)[:maxBodyRunes])
	}
	desc := clampRunes(redact(strings.TrimSpace(d.Description)), 200)
	if desc == "" {
		desc = clampRunes(firstLine(body), 120)
	}
	indexLine := clampRunes(redact(strings.TrimSpace(d.IndexLine)), 200)
	if indexLine == "" {
		indexLine = desc
	}
	project := clampRunes(strings.TrimSpace(d.Project), 40)
	if project == "" {
		project = "conversation"
	}
	slug := slugify(d.Slug)
	if slug == "note" {
		slug = slugify(title)
	}

	rel, err := uniqueNotePath(ctx, fs, day, slug, srcDigest)
	if err != nil {
		return "", "", err
	}
	now := s.now().Format(time.RFC3339)
	note := &memfile.Note{
		Path: rel,
		Frontmatter: memfile.Frontmatter{
			Name:        title,
			Description: desc,
			Tags:        sanitizeTags(d.Tags),
			Project:     project,
			Scope:       scope.Key(),
			Importance:  clampImportance(d.Importance),
			Status:      memfile.StatusActive,
			CreatedAt:   now,
			UpdatedAt:   now,
			Extra: map[string]interface{}{
				"source_digest": srcDigest,
				"auto":          true,
			},
		},
		Body: body,
	}
	if err := fs.Write(ctx, note); err != nil {
		return "", "", err
	}
	if err := s.appendIndex(ctx, fs, day, rel, scope, title, indexLine); err != nil {
		return "", "", err
	}
	return rel, indexLine, nil
}

// uniqueNotePath 生成不覆盖既有笔记的路径；同摘要的旧笔记视为重复。
func uniqueNotePath(ctx context.Context, fs *memfile.FS, day, slug, digest string) (string, error) {
	for i := 1; i <= 100; i++ {
		name := slug
		if i > 1 {
			name = fmt.Sprintf("%s-%d", slug, i)
		}
		rel := path.Join("daily", day, name+".md")
		doc, err := fs.Read(ctx, rel)
		if err != nil {
			if os.IsNotExist(err) {
				return rel, nil
			}
			return "", err
		}
		if v, ok := doc.Frontmatter.Extra["source_digest"].(string); ok && v == digest {
			return "", errDuplicate
		}
	}
	return "", fmt.Errorf("同名笔记过多: %s", slug)
}

func (s *Service) appendIndex(ctx context.Context, fs *memfile.FS, day, notePath string, scope Scope, title, line string) error {
	indexPath := path.Join("daily", day+".md")
	if _, err := fs.Read(ctx, indexPath); err != nil {
		if !os.IsNotExist(err) {
			return err
		}
		now := s.now().Format(time.RFC3339)
		index := &memfile.Note{
			Path: indexPath,
			Frontmatter: memfile.Frontmatter{
				Name:        day + " 笔记索引",
				Description: day + " 的主题笔记列表",
				Tags:        []string{"daily"},
				Scope:       scope.Key(),
				Status:      memfile.StatusActive,
				CreatedAt:   now,
				UpdatedAt:   now,
			},
			Body: "# " + day,
		}
		if err := fs.Write(ctx, index); err != nil {
			return err
		}
	}
	link := strings.TrimSuffix(notePath, ".md")
	entry := fmt.Sprintf("- [[%s|%s]] — %s\n", link, linkSafe(title), line)
	return fs.Append(ctx, indexPath, entry)
}

// slugify 生成跨平台安全的文件名：中文保留，路径分隔符与 Windows 禁用字符
// 统一换成短横线，长度截断。
func slugify(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	dash := false
	flushDash := func() {
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			dash = false
		case r == '#' || r == '\'' || r == '"' || r == '`':
			flushDash()
		default:
			flushDash()
		}
	}
	out := strings.Trim(b.String(), "-")
	if r := []rune(out); len(r) > 60 {
		out = strings.Trim(string(r[:60]), "-")
	}
	if out == "" {
		return "note"
	}
	return out
}

func sanitizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, t := range tags {
		t = clampRunes(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "#")), 24)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

func clampImportance(v int) int {
	if v < 1 {
		return 1
	}
	if v > 5 {
		return 5
	}
	return v
}

func clampRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max])
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(line, "#-*> "))
		if line != "" {
			return line
		}
	}
	return ""
}

func linkSafe(s string) string {
	s = strings.NewReplacer("[", "(", "]", ")", "|", "/").Replace(s)
	return clampRunes(s, 60)
}

// scopeDirName 把作用域标识变成目录名：保留可读部分，追加内容哈希避免
// 不同 openid 清洗后撞名。
func scopeDirName(key string) string {
	var b strings.Builder
	dash := false
	for _, r := range key {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-'
		if ok {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	name := strings.Trim(b.String(), "-")
	if r := []rune(name); len(r) > 48 {
		name = string(r[:48])
	}
	if name == "" {
		name = "scope"
	}
	sum := sha256.Sum256([]byte(key))
	return name + "-" + hex.EncodeToString(sum[:6])
}
