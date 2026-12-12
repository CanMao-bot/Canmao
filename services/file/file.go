package file

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gobot/core"
	"gobot/services/ai"
	"gobot/store/perm"
	"gobot/store/workspace"
)

// FileItem 已保存的文件记录
type FileItem struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Source    string `json:"source"` // group_xxx / private_xxx
	CreatedAt int64  `json:"created_at"`
}

type Manager struct {
	dir            string
	bot            *core.Bot
	files          core.FileUploader
	perm           *perm.Store
	retentionDays  int
	mu             sync.Mutex
	index          []FileItem
	indexScans     int                  // loadIndex 执行次数(测试用来证明不是每次都全量扫)
	indexScannedAt time.Time            // 最近一次全量扫描完成时间
	missUntil      map[string]time.Time // 名字 => 该名字在此之前不必再触发重扫
	refreshMu      sync.Mutex           // 串行化 miss 触发的重扫
	http           *http.Client
	cleanupTicker  *time.Ticker
	stopCh         chan struct{}
	workspaces     *workspace.Store
}

func New(dir string, bot *core.Bot, fu core.FileUploader, permStore *perm.Store, retentionDays int) *Manager {
	m := &Manager{
		dir:           filepath.Join(dir, "files"),
		bot:           bot,
		files:         fu,
		perm:          permStore,
		retentionDays: retentionDays,
		http:          &http.Client{Timeout: 120 * time.Second},
		stopCh:        make(chan struct{}),
		missUntil:     make(map[string]time.Time),
	}
	os.MkdirAll(m.dir, 0o755)
	m.loadIndex()
	// 启动定期清理
	if retentionDays > 0 {
		m.cleanupTicker = time.NewTicker(6 * time.Hour)
		go m.cleanupLoop()
	}
	return m
}

// Close 停止后台清理
func (m *Manager) Close() {
	select {
	case <-m.stopCh:
		return
	default:
		close(m.stopCh)
	}
	if m.cleanupTicker != nil {
		m.cleanupTicker.Stop()
	}
}

func (m *Manager) cleanupLoop() {
	for {
		select {
		case <-m.cleanupTicker.C:
			m.Cleanup()
		case <-m.stopCh:
			return
		}
	}
}

// Cleanup 删除超过保留天数的缓存文件
func (m *Manager) Cleanup() {
	if m.retentionDays <= 0 {
		return
	}
	cutoff := time.Now().Add(-time.Duration(m.retentionDays) * 24 * time.Hour).Unix()
	var removed []string
	m.mu.Lock()
	var keep []FileItem
	for _, it := range m.index {
		if it.CreatedAt > 0 && it.CreatedAt < cutoff {
			// 仅删除位于缓存目录内的文件
			if strings.HasPrefix(it.Path, m.dir) {
				_ = os.Remove(it.Path)
				removed = append(removed, it.Name)
			}
			continue
		}
		keep = append(keep, it)
	}
	m.index = keep
	m.mu.Unlock()
	if len(removed) > 0 {
		fmt.Printf("[file] 清理过期缓存文件 %d 个: %v\n", len(removed), removed)
	}
}

// enabled 群未启用且非主人时不处理
func (m *Manager) enabled(bot *core.Bot, ev *core.Event) bool {
	if !ev.IsGroup() {
		return true
	}
	if m.perm != nil && !m.perm.BotEnabled(ev.GroupID) {
		return bot.Cfg.Bot.MasterID == ev.UserID
	}
	return true
}

func (m *Manager) Name() string { return "file-manager" }

// Handle 自动下载保存消息中的图片和文件; 处理文件命令。
// 平台把图片和文件都作为消息附件下发, 不再有单独的群文件上传通知。
func (m *Manager) Handle(ctx context.Context, bot *core.Bot, ev *core.Event) bool {
	if ev.Type != "message" {
		return false
	}
	if !m.enabled(bot, ev) {
		return false
	}
	// 文件命令
	t := strings.TrimSpace(ev.Text())
	cmd, arg := cmdOfFile(t)
	switch cmd {
	case "/files", "/文件列表":
		bot.Reply(ev, m.renderList(ev))
		return true
	case "/cleanfiles", "/清理文件":
		m.Cleanup()
		bot.Reply(ev, "🗑️ 已清理过期缓存文件")
		return true
	case "/sendfile":
		return m.handleSendFile(bot, ev, arg)
	}
	// 自动保存收到的图片/文件(静默保存, 不回复提示)
	for _, seg := range ev.Message {
		if seg.Type != "image" && seg.Type != "file" {
			continue
		}
		url, _ := seg.Data["url"].(string)
		if url == "" {
			continue
		}
		name, _ := seg.Data["name"].(string)
		saved, err := m.saveFromURL(url, name, sourceOf(ev))
		if err != nil {
			fmt.Printf("[file] 保存附件 %s 失败: %v\n", name, err)
			continue
		}
		if seg.Type != "file" || !core.FeatureOn(m.bot.Cfg.Features.FileRecvHint) {
			continue
		}
		// 追加提示到 RawMessage, 让后续 AI 服务知道文件已到
		if name == "" {
			name = saved
		}
		ev.RawMessage += fmt.Sprintf(" [收到文件: %s, 已保存为 %s]", name, saved)
	}
	return false // 不消费消息, 让后续服务继续处理
}

func (m *Manager) handleSendFile(bot *core.Bot, ev *core.Event, arg string) bool {
	// 格式: /sendfile <本地文件>  (群内发送到本群; 私聊发给自己)
	ref := strings.TrimSpace(arg)
	if ref == "" {
		bot.Reply(ev, "用法: /sendfile <已保存文件名>")
		return true
	}
	path, err := m.resolveFor(core.WithEvent(context.Background(), ev), ref)
	if err != nil {
		bot.Reply(ev, err.Error())
		return true
	}
	name := filepath.Base(path)
	if ev.IsGroup() {
		if err := m.files.UploadGroupFile(ev.GroupID, path, name); err != nil {
			bot.Reply(ev, "上传失败: "+err.Error())
			return true
		}
		bot.Reply(ev, "✅ 已上传到本群: "+name)
	} else {
		if err := m.files.UploadPrivateFile(ev.UserID, path, name); err != nil {
			bot.Reply(ev, "上传失败: "+err.Error())
			return true
		}
		bot.Reply(ev, "✅ 已发送文件: "+name)
	}
	return true
}

func (m *Manager) renderList(ev *core.Event) string {
	list := m.listFor(ev)
	var b strings.Builder
	b.WriteString("📁 已保存文件")
	if m.retentionDays > 0 {
		b.WriteString(fmt.Sprintf(" (保留 %d 天)", m.retentionDays))
	}
	b.WriteString(":\n")
	if len(list) == 0 {
		b.WriteString("  (空)")
		return b.String()
	}
	for _, it := range list {
		sz := fmt.Sprintf("%.1f", float64(it.Size)/1024)
		b.WriteString(fmt.Sprintf("- %s (%s KB, %s, %s)\n", it.Name, sz, it.Source, time.Unix(it.CreatedAt, 0).Format("01-02 15:04")))
	}
	b.WriteString("\n用 /sendfile <文件名> 发送到当前会话, /cleanfiles 手动清理")
	return b.String()
}

// sourceOf 返回事件所属会话的范围目录名, 与工作区的范围命名一致。
func sourceOf(ev *core.Event) string {
	source, err := workspace.Scope(ev)
	if err != nil {
		return ""
	}
	return source
}

// cmdOfFile 提取命令首个 token 和参数
func cmdOfFile(text string) (cmd, arg string) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", ""
	}
	cmd = fields[0]
	if len(fields) > 1 {
		arg = strings.Join(fields[1:], " ")
	}
	return cmd, arg
}

// saveFromURL 从 URL 下载并保存到本地
func (m *Manager) saveFromURL(rawURL, hintName, source string) (string, error) {
	resp, err := m.http.Get(rawURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载失败: HTTP %d", resp.StatusCode)
	}
	// 限制读取大小, 防异常大文件撑爆内存 (100MB)
	const maxFileBytes = 100 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxFileBytes {
		return "", fmt.Errorf("文件超过大小上限(%dMB)", maxFileBytes>>20)
	}

	// 生成文件名
	name := hintName
	if name == "" {
		name = filenameFromURL(rawURL)
	}
	return m.saveData(data, name, source)
}

// saveData 所有接收和生成的文件共用范围目录及排他创建逻辑。
func (m *Manager) saveData(data []byte, name, source string) (string, error) {
	if name == "" {
		name = "file_" + time.Now().Format("20060102_150405")
	}
	// 去除路径分隔符
	name = strings.ReplaceAll(name, "/", "_")
	name = strings.ReplaceAll(name, "\\", "_")

	if name == "." || name == ".." {
		return "", fmt.Errorf("无效文件名")
	}
	baseRoot, err := os.OpenRoot(m.dir)
	if err != nil {
		return "", err
	}
	defer baseRoot.Close()
	root := baseRoot
	dir := m.dir
	if validSource(source) {
		if err = baseRoot.Mkdir(source, 0o755); err != nil && !os.IsExist(err) {
			return "", err
		}
		info, err := baseRoot.Lstat(source)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("会话文件目录不能为符号链接")
		}
		root, err = baseRoot.OpenRoot(source)
		if err != nil {
			return "", err
		}
		defer root.Close()
		dir = filepath.Join(m.dir, source)
	}
	path := filepath.Join(dir, name)
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if os.IsExist(err) {
		ext := filepath.Ext(name)
		name = strings.TrimSuffix(name, ext) + fmt.Sprintf("_%d", time.Now().UnixNano()) + ext
		path = filepath.Join(dir, name)
		f, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	}
	if err != nil {
		return "", err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return "", writeErr
	}
	if closeErr != nil {
		return "", closeErr
	}

	m.mu.Lock()
	m.index = append(m.index, FileItem{
		Name: name, Path: path, Size: int64(len(data)),
		Source: source, CreatedAt: time.Now().Unix(),
	})
	m.mu.Unlock()
	m.saveIndex()
	if m.workspaces != nil && validSource(source) {
		if _, err := m.workspaces.SaveAttachment(source, name, data); err != nil {
			return name, fmt.Errorf("文件已存缓存，但工作区归档失败: %w", err)
		}
	}
	return name, nil
}

// SaveFromPath 将本地路径文件登记进索引(用于上传)
func (m *Manager) RegisterLocal(path, source string) (string, error) {
	if !fileExists(path) {
		return "", fmt.Errorf("文件不存在: %s", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	name := filepath.Base(path)
	m.mu.Lock()
	m.index = append(m.index, FileItem{Name: name, Path: path, Size: info.Size(), Source: source, CreatedAt: time.Now().Unix()})
	m.mu.Unlock()
	m.saveIndex()
	return name, nil
}

// List 列出已保存文件
func (m *Manager) List() []FileItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]FileItem, len(m.index))
	copy(out, m.index)
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out
}

// ResolvePath 按名称或路径解析本地文件(主人视角: 可以访问整个文件根)。
func (m *Manager) ResolvePath(ref string) (string, error) {
	return m.resolveOwner(ref, "")
}

// resolveOwner 解析主人给出的文件引用, 顺序:
//  1. 原样尝试(保留历史行为: 相对 ref 按进程 cwd 解析);
//  2. 相对且是本地路径时, 依次按文件根 m.dir、当前会话范围目录 join 再试
//     (与 access.go 给非主人做的 filepath.Join(root, path) 对齐);
//  3. 查索引; 索引是启动时快照, 本轮外部工具新写进 data/files 的文件不在里面,
//     所以未命中时做一次 miss 触发的重扫再查。
//
// 索引刷新选"miss 触发"而不是 TTL / 目录 mtime: 命中路径零额外 IO; TTL 会有固定
// 陈旧窗口(刚生成的文件仍取不到), 而 m.dir 的 mtime 不会因 private_<id>/ 里新增
// 文件而变化, 按目录 mtime 判定还得逐个 stat 子目录。同一个名字连续 miss 用
// 2 秒负缓存挡住重扫风暴, 避免"每次调用都全量 WalkDir"。
func (m *Manager) resolveOwner(ref, scopeRoot string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("文件名为空")
	}
	var tried []string
	seen := make(map[string]bool)
	try := func(candidate string) (string, bool) {
		if candidate == "" || seen[candidate] {
			return "", false
		}
		seen[candidate] = true
		tried = append(tried, candidate)
		if fileExists(candidate) {
			return candidate, true
		}
		return "", false
	}

	if path, ok := try(ref); ok {
		return path, nil
	}
	// 只对本地相对路径做 join; ref 含 ".." 时不拼进文件根, 避免绕出 data/files。
	if !filepath.IsAbs(ref) && filepath.IsLocal(ref) {
		if path, ok := try(filepath.Join(m.dir, ref)); ok {
			return path, nil
		}
		if scopeRoot != "" {
			if path, ok := try(filepath.Join(scopeRoot, ref)); ok {
				return path, nil
			}
		}
	}
	if path, ok := m.lookupIndex(ref); ok {
		return path, nil
	}
	if m.shouldRefresh(ref) {
		m.loadIndex()
		if path, ok := m.lookupIndex(ref); ok {
			return path, nil
		}
	}
	return "", fmt.Errorf("未找到文件: %s（已尝试路径: %s；文件索引里也没有该名字）",
		ref, strings.Join(tried, ", "))
}

// lookupIndex 按文件名或相对文件根的路径在索引里查。
func (m *Manager) lookupIndex(ref string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	wantPath := filepath.ToSlash(ref)
	for _, it := range m.index {
		if it.Name == ref {
			return it.Path, true
		}
		if rel, err := filepath.Rel(m.dir, it.Path); err == nil && filepath.ToSlash(rel) == wantPath {
			return it.Path, true
		}
	}
	return "", false
}

// shouldRefresh 决定这次 miss 是否要重扫索引: 同名 miss 在 2 秒内只扫一次。
func (m *Manager) shouldRefresh(ref string) bool {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	m.mu.Lock()
	until, cached := m.missUntil[ref]
	m.mu.Unlock()
	if cached && time.Now().Before(until) {
		return false
	}
	m.mu.Lock()
	m.missUntil[ref] = time.Now().Add(2 * time.Second)
	m.mu.Unlock()
	return true
}

// indexScanCount 返回全量扫描次数(测试证据: 证明不是每次调用都 WalkDir)。
func (m *Manager) indexScanCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.indexScans
}

func (m *Manager) loadIndex() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.indexScans++
	m.index = nil
	_ = filepath.WalkDir(m.dir, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if e.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if e.IsDir() {
			return nil
		}
		info, err := e.Info()
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(m.dir, path)
		if err != nil {
			return nil
		}
		source := ""
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) > 1 && validSource(parts[0]) {
			source = parts[0]
		}
		m.index = append(m.index, FileItem{Name: e.Name(), Path: path, Source: source, Size: info.Size(), CreatedAt: info.ModTime().Unix()})
		return nil
	})
	m.indexScannedAt = time.Now()
}

func (m *Manager) saveIndex() {
	// 索引即目录扫描结果, 无需额外持久化
}

// AI 工具
func (m *Manager) Tools() []ai.Tool {
	return []ai.Tool{
		{
			Type: "function",
			Function: ai.ToolFunction{
				Name:        "list_files",
				Description: "列出 bot 已保存的文件(名称、大小、来源)",
				Parameters:  ai.ToolParameters{Type: "object", Properties: map[string]*ai.ToolParam{}},
			},
			Risk: ai.RiskLow,
			Callback: func(ctx context.Context, args map[string]interface{}) (string, error) {
				list := m.listFor(core.EventFrom(ctx))
				if len(list) == 0 {
					return "暂无已保存的文件", nil
				}
				var b strings.Builder
				for _, it := range list {
					b.WriteString(fmt.Sprintf("- %s (%d KB, %s)\n", it.Name, it.Size/1024, it.Source))
				}
				return b.String(), nil
			},
		},
		{
			Type: "function",
			Function: ai.ToolFunction{
				Name:        "upload_file_to_group",
				Description: "将本地已保存的文件上传到指定群",
				Parameters: ai.ToolParameters{Type: "object", Properties: map[string]*ai.ToolParam{
					"group_id": {Type: "string", Description: "目标群的标识"},
					"name":     {Type: "string", Description: "已保存的文件名(用 list_files 查看)"},
				}, Required: []string{"group_id", "name"}},
			},
			Risk: ai.RiskHigh,
			Callback: func(ctx context.Context, args map[string]interface{}) (string, error) {
				gid, _ := args["group_id"].(string)
				name, _ := args["name"].(string)
				path, err := m.resolveFor(ctx, name)
				if err != nil {
					return err.Error(), nil
				}
				if err := m.files.UploadGroupFile(gid, path, filepath.Base(path)); err != nil {
					return "上传失败: " + err.Error(), nil
				}
				return "已上传到群 " + gid, nil
			},
		},
		{
			Type: "function",
			Function: ai.ToolFunction{
				Name:        "send_file",
				Description: "将已保存的文件发送到当前会话(私聊发给对方/群聊发到本群)",
				Parameters: ai.ToolParameters{Type: "object", Properties: map[string]*ai.ToolParam{
					"name": {Type: "string", Description: "已保存的文件名(用 list_files 查看)"},
				}, Required: []string{"name"}},
			},
			Risk: ai.RiskHigh,
			Callback: func(ctx context.Context, args map[string]interface{}) (string, error) {
				ev := core.EventFrom(ctx)
				if ev == nil {
					return "无法获取当前会话", nil
				}
				name := args["name"].(string)
				path, err := m.resolveFor(ctx, name)
				if err != nil {
					return err.Error(), nil
				}
				base := filepath.Base(path)
				if ev.IsGroup() {
					if err := m.files.UploadGroupFile(ev.GroupID, path, base); err != nil {
						return "上传失败: " + err.Error(), nil
					}
					return "已上传到本群: " + base, nil
				}
				if err := m.files.UploadPrivateFile(ev.UserID, path, base); err != nil {
					return "发送失败: " + err.Error(), nil
				}
				return "已发送文件: " + base, nil
			},
		},
		m.readFileTool(),
		m.writeFileTool(),
		m.listDirTool(),
	}
}

// readFileTool 读取服务器本地文件
func (m *Manager) readFileTool() ai.Tool {
	t := ai.NewTool("read_file", "读取当前会话保存的文本文件。主人还可读取服务器文件。",
		map[string]*ai.ToolParam{
			"path":    {Type: "string", Description: "文件名或路径；普通用户仅限当前会话文件目录"},
			"max_len": {Type: "integer", Description: "最大读取字符数(可选, 默认4000)"},
		},
		[]string{"path"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			path, _ := args["path"].(string)
			if path == "" {
				return "错误: path 不能为空", nil
			}
			maxLen := 4000
			if v, ok := args["max_len"].(float64); ok && v > 0 {
				maxLen = int(v)
			}
			f, err := m.openFile(ctx, path)
			if err != nil {
				return "", err
			}
			defer f.Close()
			data, err := io.ReadAll(io.LimitReader(f, 4<<20))
			if err != nil {
				return "读取失败: " + err.Error(), nil
			}
			content := string(data)
			if len([]rune(content)) > maxLen {
				content = string([]rune(content)[:maxLen]) + "\n...(内容过长已截断)"
			}
			return content, nil
		})
	t.Risk = ai.RiskLow
	return t
}

// writeFileTool 写入/修改服务器文件
func (m *Manager) writeFileTool() ai.Tool {
	t := ai.NewTool("write_file", "向服务器文件写入内容。若文件不存在则创建, 存在则覆盖。可用于修改配置、创建文件等。",
		map[string]*ai.ToolParam{
			"path":    {Type: "string", Description: "文件绝对路径"},
			"content": {Type: "string", Description: "要写入的内容"},
		},
		[]string{"path", "content"},
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			if !m.fullAccess(core.EventFrom(ctx)) {
				return "", fmt.Errorf("服务器文件写入仅限主人")
			}
			path, _ := args["path"].(string)
			content, _ := args["content"].(string)
			if path == "" {
				return "错误: path 不能为空", nil
			}
			// 确保目录存在
			if dir := filepath.Dir(path); dir != "." {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					return "创建目录失败: " + err.Error(), nil
				}
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				return "写入失败: " + err.Error(), nil
			}
			sz := len([]rune(content))
			return fmt.Sprintf("✅ 已写入 %s (%d 字符)", path, sz), nil
		})
	t.Risk = ai.RiskCritical
	t.Authorize = func(ctx context.Context, _ map[string]interface{}) error {
		if !m.fullAccess(core.EventFrom(ctx)) {
			return fmt.Errorf("服务器文件写入仅限主人")
		}
		return nil
	}
	return t
}

// listDirTool 列出目录内容
func (m *Manager) listDirTool() ai.Tool {
	t := ai.NewTool("list_directory", "列出当前会话目录的文件和子目录，主人可指定服务器目录。",
		map[string]*ai.ToolParam{
			"path": {Type: "string", Description: "目录路径(可选, 默认当前会话文件目录，主人默认文件缓存目录)"},
		},
		nil,
		func(ctx context.Context, args map[string]interface{}) (string, error) {
			path, _ := args["path"].(string)
			f, err := m.openFile(ctx, path)
			if err != nil {
				return "", err
			}
			defer f.Close()
			entries, err := f.ReadDir(-1)
			if err != nil {
				return "读取目录失败: " + err.Error(), nil
			}
			var b strings.Builder
			b.WriteString("📂 " + path + ":\n")
			for _, e := range entries {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				info, err := e.Info()
				if err == nil {
					b.WriteString(fmt.Sprintf("- %s (%d KB)\n", name, info.Size()/1024))
				} else {
					b.WriteString("- " + name + "\n")
				}
			}
			return b.String(), nil
		})
	t.Risk = ai.RiskLow
	return t
}

func filenameFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	base := filepath.Base(u.Path)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	return base
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func md5hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

var _ = md5hex
