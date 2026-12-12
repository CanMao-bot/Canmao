// Package modelwin 持久化主人手动设置的单个模型上下文窗口。
//
// 语义: “手动覆盖”优先于 provider 上报、models.dev 目录、内置表和默认值。
// 键是模型 ID(小写)；值是 token 数。文件缺失或损坏不影响启动，按无覆盖处理。
package modelwin

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type fileFormat struct {
	Models map[string]int `json:"models"`
}

// Store 是一个可并发读取的 JSON 文件。
type Store struct {
	path string
}

func New(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	return &Store{path: filepath.Join(dir, "model_windows.json")}, nil
}

// NewAt 供测试直接指定文件路径。
func NewAt(path string) *Store { return &Store{path: path} }

func normalize(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

// Load 返回模型 ID(小写) → token 数。文件不存在时返回空表。
func (s *Store) Load() (map[string]int, error) {
	out := map[string]int{}
	if s == nil {
		return out, nil
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return out, nil
		}
		return out, err
	}
	var f fileFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		return out, fmt.Errorf("解析 %s: %w", s.path, err)
	}
	for k, v := range f.Models {
		if v > 0 {
			out[normalize(k)] = v
		}
	}
	return out, nil
}

// Save 原子写入(先写临时文件再改名)，避免半截文件。
func (s *Store) Save(models map[string]int) error {
	if s == nil {
		return fmt.Errorf("modelwin store 未初始化")
	}
	f := fileFormat{Models: map[string]int{}}
	for k, v := range models {
		if v > 0 {
			f.Models[normalize(k)] = v
		}
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".model_windows-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, s.path)
}
