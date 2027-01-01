package autonote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"time"

	"gobot/store/memfile"
)

// RecordNotice 把一条“必须留下”的结论写进指定作用域的记忆层。
//
// 它是给后台子代理的降级通道：主动消息推送失败时，结果不能消失，必须落在
// 与用户会话相同的作用域目录里，等下次检索/对话时还能找到。与自动笔记共用
// 同一套 fsFor 作用域隔离与 redact 脱敏，不改变既有蒸馏语义。
func (s *Service) RecordNotice(ctx context.Context, scope Scope, title, body string) (string, error) {
	if !scope.Valid() {
		return "", fmt.Errorf("缺少会话作用域，拒绝写入跨作用域记忆")
	}
	fs, err := s.fsFor(scope.Key())
	if err != nil {
		return "", err
	}
	title = clampRunes(redact(strings.TrimSpace(title)), 80)
	body = strings.TrimSpace(redact(body))
	if title == "" || body == "" {
		return "", fmt.Errorf("降级结论缺少标题或正文")
	}
	if len([]rune(body)) > maxBodyRunes {
		body = string([]rune(body)[:maxBodyRunes])
	}
	sum := sha256.Sum256([]byte(title + "\x00" + body + "\x00" + s.now().Format(time.RFC3339Nano)))
	suffix := hex.EncodeToString(sum[:3])
	slug := slugify(title)
	if slug == "note" {
		slug = "subagent-result"
	}
	day := s.now().Format("2006-01-02")
	rel := path.Join("daily", day, slug+"-"+suffix+".md")
	now := s.now().Format(time.RFC3339)
	note := &memfile.Note{
		Path: rel,
		Frontmatter: memfile.Frontmatter{
			Name:        title,
			Description: clampRunes(firstLine(body), 200),
			Tags:        []string{"subagent-result"},
			Scope:       scope.Key(),
			Status:      memfile.StatusActive,
			CreatedAt:   now,
			UpdatedAt:   now,
			Extra: map[string]interface{}{
				"source": "subagent",
			},
		},
		Body: body,
	}
	if err := fs.Write(ctx, note); err != nil {
		return "", err
	}
	// 索引是给人看的辅助信息；写失败不影响“结论已落盘”，只记一条 WARN。
	if err := s.appendIndex(ctx, fs, day, rel, scope, title, firstLine(body)); err != nil {
		s.warnf("notice_index_failed path=%s err=%v", rel, err)
	}
	return rel, nil
}
