package file

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"gobot/core"
	"gobot/services/authority"
	"gobot/store/workspace"
)

func (m *Manager) isOwner(ev *core.Event) bool {
	return ev != nil && ev.UserID != "" && m.bot.Cfg.Bot.MasterID == ev.UserID
}

// fullAccess 决定是否允许越过会话文件目录。主人永远可以; 群主/超管只有
// 在 privilege.owner_file_access 显式打开时才获得同一能力(默认关闭)。
func (m *Manager) fullAccess(ev *core.Event) bool {
	if m.isOwner(ev) {
		return true
	}
	if ev == nil || !ev.IsGroup() || m.bot == nil || m.bot.Cfg == nil || !m.bot.Cfg.Privilege.OwnerFileAccess {
		return false
	}
	level, _ := authority.LevelOf(m.bot, m.perm, ev, false)
	return level >= authority.LevelSuper
}

func validSource(source string) bool { return workspace.ValidScope(source) }

func (m *Manager) scopeRoot(ev *core.Event) (string, error) {
	if ev == nil || ev.UserID == "" {
		return "", fmt.Errorf("缺少文件访问身份")
	}
	return filepath.Abs(filepath.Join(m.dir, sourceOf(ev)))
}

// SaveMedia 保存生成的媒体并登记来源, 返回可交给适配层上传的绝对路径。
func (m *Manager) SaveMedia(ctx context.Context, name string, data []byte) (string, error) {
	ev := core.EventFrom(ctx)
	if ev == nil || sourceOf(ev) == "" {
		return "", fmt.Errorf("缺少文件保存身份")
	}
	name, err := m.saveData(data, name, sourceOf(ev))
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(m.dir, sourceOf(ev), name))
}

// OpenRoot 在打开文件时执行目录约束，阻止 ..、符号链接和路径替换逃逸。
func (m *Manager) openFile(ctx context.Context, path string) (*os.File, error) {
	ev := core.EventFrom(ctx)
	if m.fullAccess(ev) {
		if path == "" {
			path = m.dir
		}
		return os.Open(path)
	}
	rootPath, err := m.scopeRoot(ev)
	if err != nil {
		return nil, err
	}
	if path == "" {
		path = "."
	}
	if info, err := os.Lstat(rootPath); err != nil {
		return nil, err
	} else if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("会话文件目录不能为符号链接")
	}
	if filepath.IsAbs(path) {
		path, err = filepath.Rel(rootPath, path)
		if err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.Open(path)
}

func (m *Manager) listFor(ev *core.Event) []FileItem {
	items := m.List()
	if m.fullAccess(ev) {
		return items
	}
	if ev == nil {
		return nil
	}
	filtered := make([]FileItem, 0, len(items))
	for _, it := range items {
		if it.Source == sourceOf(ev) {
			filtered = append(filtered, it)
		}
	}
	return filtered
}

func (m *Manager) resolveFor(ctx context.Context, ref string) (string, error) {
	if m.workspaces != nil {
		if path, err := m.workspaces.ResolveFile(ctx, ref); err == nil {
			return path, nil
		}
	}
	ev := core.EventFrom(ctx)
	if m.fullAccess(ev) {
		// 主人的裸文件名也要能落到当前会话范围目录: 与下面非主人分支的
		// filepath.Join(root, path) 对齐, 而不是只按进程 cwd 和文件根找。
		scopeRoot := ""
		if root, err := m.scopeRoot(ev); err == nil {
			scopeRoot = root
		}
		return m.resolveOwner(ref, scopeRoot)
	}
	root, err := m.scopeRoot(ev)
	if err != nil {
		return "", err
	}
	path := ref
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	f, err := m.openFile(ctx, path)
	if err != nil {
		return "", fmt.Errorf("文件不属于当前会话或不存在: %w", err)
	}
	f.Close()
	return filepath.EvalSymlinks(path)
}
