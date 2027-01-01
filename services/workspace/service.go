package workspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"gobot/services/ai"
	store "gobot/store/workspace"
)

type Service struct {
	store    *store.Store
	rgBinary string
	budget   int
}

func New(st *store.Store, rgBinary string, budget int) *Service {
	if rgBinary == "" {
		rgBinary = "rg"
	}
	if budget <= 0 {
		budget = 3000
	}
	return &Service{store: st, rgBinary: rgBinary, budget: budget}
}

func encode(value interface{}) string { data, _ := json.Marshal(value); return string(data) }
func number(args map[string]interface{}, key string, fallback, maximum int) int {
	value, ok := args[key].(float64)
	if !ok {
		return fallback
	}
	if value < 0 {
		return 0
	}
	if value > float64(maximum) {
		return maximum
	}
	return int(value)
}

func (s *Service) Tools() []ai.Tool {
	info := ai.NewTool("workspace_info", "查看当前工作区。每个QQ群固定一个共享工作区，私聊按用户独立；与AI会话切换/清空无关，文件持久保存。收到的附件归档在attachments/，相对路径均以本工作区为准。", nil, nil, func(ctx context.Context, args map[string]interface{}) (string, error) {
		h, err := s.store.Open(ctx)
		if err != nil {
			return "", err
		}
		defer h.Close()
		return encode(map[string]interface{}{"scope": h.Scope, "root": h.Dir, "attachments": "attachments/", "persistent": true}), nil
	})
	info.Risk = ai.RiskLow
	list := ai.NewTool("workspace_list", "列出当前工作区的目录和文件，支持recursive递归及offset/limit分页。路径只能属于当前工作区；默认不显示.trash回收站。", map[string]*ai.ToolParam{
		"path": {Type: "string"}, "recursive": {Type: "boolean"}, "offset": {Type: "integer"}, "limit": {Type: "integer"},
	}, nil, s.list)
	list.Risk = ai.RiskLow
	read := ai.NewTool("workspace_read", "读取工作区文本文件。offset/limit按字符分页；可用line指定起始行（从1开始），用于查看rg命中位置。按next_offset继续，勿把分页当作全部内容。", map[string]*ai.ToolParam{
		"path": {Type: "string"}, "offset": {Type: "integer"}, "limit": {Type: "integer"}, "line": {Type: "integer"},
	}, []string{"path"}, s.read)
	read.Risk = ai.RiskLow
	manage := ai.NewTool("workspace_manage", "管理当前工作区文件：write写入content（默认拒绝覆盖；overwrite=true时先备份旧文件到.trash）；mkdir建目录；move/copy使用target；delete移到.trash回收站。可move回原位置恢复，禁止删除工作区根目录。不访问其他群或服务器文件。修改需确认。", map[string]*ai.ToolParam{
		"action": {Type: "string", Enum: []string{"write", "mkdir", "move", "copy", "delete"}}, "path": {Type: "string"}, "content": {Type: "string"}, "target": {Type: "string"}, "overwrite": {Type: "boolean"},
	}, []string{"action", "path"}, s.manage)
	manage.Risk = ai.RiskMedium
	search := ai.NewTool("workspace_rg", "使用真实ripgrep搜索当前工作区文本，返回相对文件路径、行号和命中行。支持正则、fixed_strings、ignore_case、glob（如**/*.go）、path以及offset/limit分页。不运行shell，不跨工作区，跳过符号链接、二进制文件和.trash；有扫描大小上限，partial/skipped不为0时不可断言全库无结果。", map[string]*ai.ToolParam{
		"pattern": {Type: "string"}, "path": {Type: "string"}, "glob": {Type: "string"}, "fixed_strings": {Type: "boolean"}, "ignore_case": {Type: "boolean"}, "offset": {Type: "integer"}, "limit": {Type: "integer"},
	}, []string{"pattern"}, s.search)
	search.Risk = ai.RiskLow
	return []ai.Tool{info, list, read, manage, search}
}

func (s *Service) list(ctx context.Context, args map[string]interface{}) (string, error) {
	h, err := s.store.Open(ctx)
	if err != nil {
		return "", err
	}
	defer h.Close()
	h.Mu.RLock()
	defer h.Mu.RUnlock()
	name, _ := args["path"].(string)
	rel, err := h.Relative(name)
	if err != nil {
		return "", err
	}
	recursive, _ := args["recursive"].(bool)
	start := number(args, "offset", 0, 1000000)
	limit := number(args, "limit", 20, 50)
	if limit < 1 {
		limit = 1
	}
	rows := []interface{}{}
	seen := 0
	more := false
	err = fs.WalkDir(h.Root.FS(), filepath.ToSlash(rel), func(path string, e fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if path == filepath.ToSlash(rel) {
			return nil
		}
		if e.Name() == ".trash" && e.IsDir() {
			return fs.SkipDir
		}
		if e.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if seen >= start {
			info, err := e.Info()
			if err != nil {
				return err
			}
			row := map[string]interface{}{"path": path, "directory": e.IsDir(), "size": info.Size()}
			candidate := append(rows, row)
			if len(rows) >= limit || len([]rune(encode(candidate))) > s.budget-300 {
				if len(rows) == 0 {
					return fmt.Errorf("目录项过长，请从更具体的子目录查询或增加tool_result_max")
				}
				more = true
				return fs.SkipAll
			}
			rows = candidate
		}
		seen++
		if e.IsDir() && !recursive {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	out := map[string]interface{}{"entries": rows, "offset": start}
	if more {
		out["next_offset"] = start + len(rows)
	}
	return encode(out), nil
}

func (s *Service) read(ctx context.Context, args map[string]interface{}) (string, error) {
	h, err := s.store.Open(ctx)
	if err != nil {
		return "", err
	}
	defer h.Close()
	h.Mu.RLock()
	defer h.Mu.RUnlock()
	name, _ := args["path"].(string)
	rel, err := h.Relative(name)
	if err != nil {
		return "", err
	}
	data, err := store.ReadRegular(h.Root, rel, 8<<20)
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("二进制文件请使用send_file发送")
	}
	text := []rune(string(data))
	offset := number(args, "offset", 0, len(text))
	line := number(args, "line", 1, len(text)+1)
	if _, ok := args["line"]; ok {
		offset = 0
		for current := 1; offset < len(text) && current < line; offset++ {
			if text[offset] == '\n' {
				current++
			}
		}
	}
	limit := number(args, "limit", 1000, 2000)
	if limit < 1 {
		limit = 1
	}
	for {
		end := offset + limit
		if end > len(text) {
			end = len(text)
		}
		out := map[string]interface{}{"path": filepath.ToSlash(rel), "content": string(text[offset:end]), "offset": offset, "total_chars": len(text)}
		if end < len(text) {
			out["next_offset"] = end
		}
		encoded := encode(out)
		if len([]rune(encoded)) <= s.budget || limit == 1 {
			return encoded, nil
		}
		limit /= 2
	}
}

func trash(h *store.Handle, path string) (string, error) {
	if path == "." || path == ".trash" {
		return "", fmt.Errorf("不能删除或覆盖工作区根目录/回收站")
	}
	if err := h.Root.MkdirAll(".trash", 0700); err != nil {
		return "", err
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	target := filepath.Join(".trash", fmt.Sprintf("%d-%s-%s", time.Now().UnixNano(), hex.EncodeToString(nonce[:]), filepath.Base(path)))
	if err := h.Root.Rename(path, target); err != nil {
		return "", err
	}
	return filepath.ToSlash(target), nil
}

func (s *Service) manage(ctx context.Context, args map[string]interface{}) (string, error) {
	h, err := s.store.Open(ctx)
	if err != nil {
		return "", err
	}
	defer h.Close()
	h.Mu.Lock()
	defer h.Mu.Unlock()
	name, _ := args["path"].(string)
	rel, err := h.Relative(name)
	if err != nil {
		return "", err
	}
	if rel == "." || rel == ".trash" {
		return "", fmt.Errorf("不能修改工作区根目录/回收站本身")
	}
	action, _ := args["action"].(string)
	out := map[string]interface{}{"success": true, "path": filepath.ToSlash(rel), "action": action}
	switch action {
	case "mkdir":
		err = h.Root.MkdirAll(rel, 0700)
	case "delete":
		var target string
		target, err = trash(h, rel)
		out["trash_path"] = target
	case "write", "copy", "move":
		destination := rel
		var data []byte
		if action == "write" {
			content, ok := args["content"].(string)
			if !ok {
				return "", fmt.Errorf("write必须提供content")
			}
			data = []byte(content)
		} else {
			target, _ := args["target"].(string)
			if target == "" {
				return "", fmt.Errorf("move/copy必须提供target")
			}
			destination, err = h.Relative(target)
			if err != nil {
				return "", err
			}
			if destination == "." || destination == ".trash" || destination == rel {
				return "", fmt.Errorf("无效目标路径")
			}
			if action == "copy" {
				data, err = store.ReadRegular(h.Root, rel, 32<<20)
				if err != nil {
					return "", err
				}
			} else {
				if _, err := h.Root.Stat(rel); err != nil {
					return "", err
				}
			}
			out["target"] = filepath.ToSlash(destination)
		}
		if len(data) > 32<<20 {
			return "", fmt.Errorf("文件超过32MiB")
		}
		if info, statErr := h.Root.Lstat(destination); statErr == nil {
			overwrite, _ := args["overwrite"].(bool)
			if !overwrite {
				return "", fmt.Errorf("目标已存在；需要覆盖时显式设置overwrite=true")
			}
			if info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("禁止覆盖目录或符号链接")
			}
			backup, backupErr := trash(h, destination)
			if backupErr != nil {
				return "", backupErr
			}
			out["backup_path"] = backup
		} else if !os.IsNotExist(statErr) {
			return "", statErr
		}
		if err = h.Root.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			break
		}
		if action == "move" {
			err = h.Root.Rename(rel, destination)
		} else {
			var f *os.File
			f, err = h.Root.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err == nil {
				_, err = f.Write(data)
				closeErr := f.Close()
				if err == nil {
					err = closeErr
				}
			}
		}
	default:
		return "", fmt.Errorf("不支持的工作区操作")
	}
	if err != nil {
		out["success"] = false
		return encode(out), err
	}
	return encode(out), nil
}
