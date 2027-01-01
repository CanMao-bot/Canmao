// Package workspace manages durable conversation directories, independent of AI sessions.
package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gobot/core"
)

type Store struct {
	dir   string
	root  *os.Root
	locks sync.Map
}

type Handle struct {
	Root  *os.Root
	Dir   string
	Scope string
	Mu    *sync.RWMutex
}

func New(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("工作区根目录不能为符号链接")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Store{dir: dir, root: root}, nil
}

func (s *Store) Close() error  { return s.root.Close() }
func (h *Handle) Close() error { return h.Root.Close() }

func Scope(ev *core.Event) (string, error) {
	if ev == nil || ev.UserID == "" {
		return "", fmt.Errorf("缺少真实工作区身份")
	}
	if ev.IsGroup() && ev.GroupID != "" {
		return scopeName("group_", ev.GroupID), nil
	}
	if ev.IsPrivate() && ev.GroupID == "" {
		return scopeName("private_", ev.UserID), nil
	}
	return "", fmt.Errorf("工作区仅支持有效群聊或私聊")
}

// scopeName 把平台标识转换为目录名。标识只含字母数字时直接使用,
// 其余字符(或过长的标识)改用摘要, 保证目录名不含路径分隔符。
func scopeName(prefix, id string) string {
	safe := id != ""
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			safe = false
			break
		}
	}
	if safe && len(id) <= 64 {
		return prefix + id
	}
	sum := sha256.Sum256([]byte(id))
	return prefix + hex.EncodeToString(sum[:16])
}

func ValidScope(scope string) bool {
	for _, prefix := range []string{"group_", "private_"} {
		if strings.HasPrefix(scope, prefix) {
			id := strings.TrimPrefix(scope, prefix)
			return id != "" && len(id) <= 64 && scopeName(prefix, id) == scope
		}
	}
	return false
}

func (s *Store) openScope(scope string) (*Handle, error) {
	if !ValidScope(scope) {
		return nil, fmt.Errorf("无效工作区来源")
	}
	lock, _ := s.locks.LoadOrStore(scope, &sync.RWMutex{})
	if err := s.root.Mkdir(scope, 0700); err != nil && !os.IsExist(err) {
		return nil, err
	}
	info, err := s.root.Lstat(scope)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("工作区必须为独立目录，不能为符号链接")
	}
	root, err := s.root.OpenRoot(scope)
	if err != nil {
		return nil, err
	}
	return &Handle{Root: root, Dir: filepath.Join(s.dir, scope), Scope: scope, Mu: lock.(*sync.RWMutex)}, nil
}

func (s *Store) Open(ctx context.Context) (*Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scope, err := Scope(core.EventFrom(ctx))
	if err != nil {
		return nil, err
	}
	return s.openScope(scope)
}

func (s *Store) Directory(ctx context.Context) (string, error) {
	h, err := s.Open(ctx)
	if err != nil {
		return "", err
	}
	defer h.Close()
	return h.Dir, nil
}

// Relative accepts only locations in this workspace, including on Windows.
func (h *Handle) Relative(name string) (string, error) {
	if name == "" {
		return ".", nil
	}
	if filepath.IsAbs(name) {
		var err error
		name, err = filepath.Rel(h.Dir, name)
		if err != nil {
			return "", err
		}
	}
	name = filepath.FromSlash(strings.ReplaceAll(name, `\`, "/"))
	if strings.ContainsAny(name, ":\x00") || filepath.VolumeName(name) != "" {
		return "", fmt.Errorf("路径不属于当前工作区")
	}
	name = filepath.Clean(name)
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("禁止越出当前工作区")
	}
	return name, nil
}

func (s *Store) ResolveFile(ctx context.Context, name string) (string, error) {
	h, err := s.Open(ctx)
	if err != nil {
		return "", err
	}
	defer h.Close()
	rel, err := h.Relative(name)
	if err != nil {
		return "", err
	}
	f, err := h.Root.Open(rel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("目标不是普通文件")
	}
	return filepath.Join(h.Dir, rel), nil
}

// SaveAttachment copies cached media to durable storage without replacing user files.
func (s *Store) SaveAttachment(source, name string, data []byte) (string, error) {
	h, err := s.openScope(source)
	if err != nil {
		return "", err
	}
	defer h.Close()
	h.Mu.Lock()
	defer h.Mu.Unlock()
	if name == "" || filepath.Base(name) != name || strings.ContainsAny(name, `/\:`) || name == "." || name == ".." {
		return "", fmt.Errorf("无效附件名")
	}
	if err := h.Root.MkdirAll("attachments", 0700); err != nil {
		return "", err
	}
	rel := filepath.Join("attachments", name)
	f, err := h.Root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if os.IsExist(err) {
		return filepath.Join(h.Dir, rel), nil
	}
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		_ = h.Root.Remove(rel)
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	return filepath.Join(h.Dir, rel), nil
}

func ReadRegular(root *os.Root, name string, maximum int64) ([]byte, error) {
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("只支持普通文件")
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("只支持普通文件")
	}
	if info.Size() > maximum {
		return nil, fmt.Errorf("文件超过大小上限")
	}
	data, err := io.ReadAll(io.LimitReader(f, maximum+1))
	if err == nil && int64(len(data)) > maximum {
		return nil, fmt.Errorf("文件超过大小上限")
	}
	return data, err
}
