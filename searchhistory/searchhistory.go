// Package searchhistory 负责搜索历史的 JSON 持久化：去重置顶、上限裁剪。
package searchhistory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// MaxEntries 是搜索历史条数上限，超出时裁剪最旧记录。
const MaxEntries = 50

// Store 读写搜索历史 JSON 文件；所有方法并发安全。
type Store struct {
	mu      sync.Mutex
	path    string
	entries []string
}

// NewStore 加载搜索历史文件（不存在则视为空历史）；父目录自动创建。
func NewStore(path string) (*Store, error) {
	s := &Store{path: path}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建搜索历史目录: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("读取搜索历史文件: %w", err)
	}
	if len(data) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s.entries); err != nil {
		return nil, fmt.Errorf("解析搜索历史文件: %w", err)
	}
	return s, nil
}

// Add 记录一次搜索：去重精确匹配后置顶；超出上限裁剪；空串忽略。
func (s *Store) Add(query string) error {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.removeLocked(query)
	s.entries = append([]string{query}, s.entries...)
	if len(s.entries) > MaxEntries {
		s.entries = s.entries[:MaxEntries]
	}
	return s.saveLocked()
}

// Remove 删除指定 query 的记录；不存在时返回 nil。
func (s *Store) Remove(query string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.removeLocked(query) {
		return nil
	}
	return s.saveLocked()
}

// Clear 清空全部搜索历史（写盘为空数组 []，而非 null）。
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = []string{}
	return s.saveLocked()
}

// Entries 返回搜索历史副本（新记录在前）。
func (s *Store) Entries() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.entries...)
}

// removeLocked 移除精确匹配的记录，返回是否移除过（调用方须持锁）。
func (s *Store) removeLocked(query string) bool {
	removed := false
	out := make([]string, 0, len(s.entries))
	for _, e := range s.entries {
		if e == query {
			removed = true
			continue
		}
		out = append(out, e)
	}
	s.entries = out
	return removed
}

// saveLocked 原子写盘：先写临时文件再重命名（调用方须持锁）。
func (s *Store) saveLocked() error {
	data, err := json.MarshalIndent(s.entries, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化搜索历史: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("写入搜索历史文件: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("写入搜索历史文件: %w", err)
	}
	return nil
}
