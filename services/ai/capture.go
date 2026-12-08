package ai

import (
	"context"
	"encoding/base64"
	"fmt"
	"path/filepath"
	"sync"

	"gobot/core"
)

type toolImagesKey struct{}
type toolImages struct {
	mu   sync.Mutex
	urls []string
}

func (images *toolImages) take() []string {
	images.mu.Lock()
	defer images.mu.Unlock()
	urls := images.urls
	images.urls = nil
	return urls
}

// SaveToolImage keeps tool captures in the same file scope as received media.
func (s *Service) SaveToolImage(ctx context.Context, name string, data []byte, send bool) (string, error) {
	ev := core.EventFrom(ctx)
	if ev == nil || ev.UserID == "" {
		return "", errNoEvent
	}
	if s.fileSaver == nil {
		return "", fmt.Errorf("文件保存服务未配置")
	}
	if err := s.checkRunGroupAI(ctx); err != nil {
		return "", err
	}
	path, err := s.fileSaver(ctx, name, data)
	if err != nil {
		return "", err
	}
	if images, ok := ctx.Value(toolImagesKey{}).(*toolImages); ok {
		images.mu.Lock()
		images.urls = append(images.urls, "data:image/png;base64,"+base64.StdEncoding.EncodeToString(data))
		images.mu.Unlock()
	}
	out := map[string]interface{}{"saved": true, "file": filepath.Base(path), "path": path, "sent": false}
	if send {
		if err := s.checkRunGroupAI(ctx); err != nil {
			out["send_error"] = err.Error()
			return qqEncode(out), nil
		}
		// 图片以 base64 内容直接上传到平台, 不依赖本机路径。
		segs := []core.Segment{core.ImageSegment("base64://" + base64.StdEncoding.EncodeToString(data))}
		if ev.IsGroup() {
			err = s.bot.Sender.SendGroupMsg(ev.GroupID, ev.UserID, segs)
		} else {
			err = s.bot.Sender.SendPrivateMsg(ev.UserID, segs)
		}
		if err != nil {
			out["send_error"] = err.Error()
		} else {
			out["sent"] = true
		}
	}
	return qqEncode(out), nil
}
