package file

import (
	"fmt"
	"os"
	"path/filepath"

	"gobot/store/workspace"
)

// SetWorkspaces archives existing scoped cache files without moving/deleting them.
// Future received/generated media is archived by saveData as well.
func (m *Manager) SetWorkspaces(st *workspace.Store) (int, error) {
	m.workspaces = st
	if st == nil {
		return 0, nil
	}
	root, err := os.OpenRoot(m.dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	count := 0
	for _, item := range m.List() {
		if !validSource(item.Source) {
			continue
		}
		rel, err := filepath.Rel(m.dir, item.Path)
		if err != nil || !filepath.IsLocal(rel) {
			continue
		}
		data, err := workspace.ReadRegular(root, rel, 100<<20)
		if err != nil {
			return count, fmt.Errorf("归档缓存文件失败: %w", err)
		}
		if _, err := st.SaveAttachment(item.Source, item.Name, data); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}
