// Package notewm 持久化自动笔记的“水位”：每个会话已经处理到第几条消息。
//
// 水位必须跨重启保留，否则重启后会把同一段对话再蒸馏一遍。存储方式沿用
// store/mood 的做法：一个小 JSON 文件 + 进程内缓存 + 临时文件 rename 原子落盘。
// 它只是内部状态，不是记忆产物；产物始终是 memfile 里的 markdown。
package notewm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const fileName = "note-watermarks.json"

// Store 是水位存储。Get/Put 的签名与 services/autonote.Watermarks 一致，
// 这样存储层不需要反向依赖服务层。
type Store struct {
	path string

	mu      sync.Mutex
	records map[string]record
}

type record struct {
	Seq       int    `json:"seq"`        // 已处理的消息条数（= 下次继续的下标）
	Digest    string `json:"digest"`     // 第 seq 条消息的指纹，用于识别历史被压缩
	UpdatedAt int64  `json:"updated_at"` // unix 秒
}

// New 打开（必要时创建）数据目录下的水位文件。
func New(dir string) (*Store, error) {
	if dir == "" {
		return nil, fmt.Errorf("数据目录不能为空")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录: %w", err)
	}
	s := &Store{path: filepath.Join(dir, fileName), records: map[string]record{}}
	data, err := os.ReadFile(s.path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.records); err != nil {
			return nil, fmt.Errorf("解析 %s: %w", fileName, err)
		}
		if s.records == nil {
			s.records = map[string]record{}
		}
	case os.IsNotExist(err):
		// 首次运行，空表即可。
	default:
		return nil, err
	}
	return s, nil
}

// Get 返回某个会话的水位；不存在时 ok=false。
func (s *Store) Get(key string) (seq int, digest string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, found := s.records[key]
	if !found {
		return 0, "", false
	}
	return r.Seq, r.Digest, true
}

// Put 更新并落盘。只有真正变化时才写文件，避免无谓的磁盘写。
func (s *Store) Put(key string, seq int, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := record{Seq: seq, Digest: digest, UpdatedAt: timeNow()}
	if old, ok := s.records[key]; ok && old.Seq == r.Seq && old.Digest == r.Digest {
		return nil
	}
	s.records[key] = r
	data, err := json.MarshalIndent(s.records, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".notewm-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}
