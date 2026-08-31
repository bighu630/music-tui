package searchhistory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(filepath.Join(t.TempDir(), "searchhistory.json"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestNewStoreEmptyLoad(t *testing.T) {
	// 不存在文件视为空
	s, err := NewStore(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("want nil error, got %v", err)
	}
	if len(s.Entries()) != 0 {
		t.Errorf("want empty entries, got %v", s.Entries())
	}
	// 空文件视为空
	path := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(path, []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	s2, err := NewStore(path)
	if err != nil {
		t.Fatalf("empty file should not error: %v", err)
	}
	if len(s2.Entries()) != 0 {
		t.Errorf("want empty entries for empty file, got %v", s2.Entries())
	}
}

func TestNewStoreCreatesParentDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "searchhistory.json")
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add("hello"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("文件未创建: %v", err)
	}
}

func TestNewStoreCorruptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "searchhistory.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(path); err == nil {
		t.Error("损坏文件应报错")
	}
}

func TestAddDedupAndTop(t *testing.T) {
	s := newTestStore(t)
	if err := s.Add("foo"); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("bar"); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("foo"); err != nil {
		t.Fatal(err)
	}
	entries := s.Entries()
	if len(entries) != 2 {
		t.Fatalf("len = %d, want 2（去重）", len(entries))
	}
	if entries[0] != "foo" || entries[1] != "bar" {
		t.Errorf("顺序 = %v, want [foo bar]", entries)
	}
}

func TestAddExactMatchDedup(t *testing.T) {
	s := newTestStore(t)
	_ = s.Add("foo")
	_ = s.Add("Foo")
	if got := len(s.Entries()); got != 2 {
		t.Fatalf("len = %d, want 2（精确匹配去重）", got)
	}
}

func TestAddTrimSpaceAndEmpty(t *testing.T) {
	s := newTestStore(t)
	if err := s.Add("  hello  "); err != nil {
		t.Fatal(err)
	}
	entries := s.Entries()
	if len(entries) != 1 || entries[0] != "hello" {
		t.Fatalf("TrimSpace 失败: %v", entries)
	}
	// 空串直接返回 nil，不新增
	if err := s.Add("   "); err != nil {
		t.Fatalf("空串应返回 nil: %v", err)
	}
	if err := s.Add(""); err != nil {
		t.Fatalf("空串应返回 nil: %v", err)
	}
	if got := len(s.Entries()); got != 1 {
		t.Fatalf("空串不应新增: len=%d", got)
	}
}

func TestAddTrimsToLimit(t *testing.T) {
	s := newTestStore(t)
	total := MaxEntries + 20
	for i := 0; i < total; i++ {
		if err := s.Add(fmt.Sprintf("q%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	entries := s.Entries()
	if len(entries) != MaxEntries {
		t.Fatalf("len = %d, want %d", len(entries), MaxEntries)
	}
	if entries[0] != fmt.Sprintf("q%03d", total-1) {
		t.Errorf("最新 = %s, want %03d", entries[0], total-1)
	}
	if entries[MaxEntries-1] != fmt.Sprintf("q%03d", total-MaxEntries) {
		t.Errorf("最旧 = %s, want %03d", entries[MaxEntries-1], total-MaxEntries)
	}
}

func TestPersistRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "searchhistory.json")
	s1, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s1.Add("hello")
	_ = s1.Add("world")

	s2, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	entries := s2.Entries()
	if len(entries) != 2 || entries[0] != "world" || entries[1] != "hello" {
		t.Fatalf("重载后 entries = %v, want [world hello]", entries)
	}
	// 验证持久化文件为 JSON 数组且 MarshalIndent
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(data))
	if !strings.HasPrefix(trimmed, "[") {
		t.Fatalf("文件内容应为 JSON 数组: %q", trimmed)
	}
}

func TestRemove(t *testing.T) {
	s := newTestStore(t)
	_ = s.Add("a")
	_ = s.Add("b")
	if err := s.Remove("a"); err != nil {
		t.Fatal(err)
	}
	entries := s.Entries()
	if len(entries) != 1 || entries[0] != "b" {
		t.Errorf("entries = %v, want [b]", entries)
	}
	// 删除不存在的记录不报错
	if err := s.Remove("a"); err != nil {
		t.Fatalf("重复删除: %v", err)
	}
}

func TestClear(t *testing.T) {
	s := newTestStore(t)
	_ = s.Add("a")
	if err := s.Clear(); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Entries()); got != 0 {
		t.Fatalf("len = %d, want 0", got)
	}
	// 写盘应为空数组 [] 而非 null
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != "[]" {
		t.Fatalf("文件内容 = %q, want %q（避免 null）", got, "[]")
	}
}

func TestConcurrentAccess(t *testing.T) {
	s := newTestStore(t)
	const workers = 4
	const perWorker = 30 // 4*30=120 > MaxEntries 50，确保触发裁剪
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				q := fmt.Sprintf("g%d-%02d", w, i)
				if err := s.Add(q); err != nil {
					errCh <- fmt.Errorf("Add(%s): %w", q, err)
					return
				}
				if entries := s.Entries(); len(entries) > MaxEntries {
					errCh <- fmt.Errorf("Entries len = %d, want <= %d", len(entries), MaxEntries)
					return
				}
				if i%10 == 0 {
					if err := s.Remove("ghost-"+q); err != nil {
						errCh <- fmt.Errorf("Remove(%s): %w", q, err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	entries := s.Entries()
	if len(entries) > MaxEntries {
		t.Fatalf("len = %d, want <= %d", len(entries), MaxEntries)
	}
	seen := make(map[string]bool)
	for _, e := range entries {
		if seen[e] {
			t.Errorf("重复: %q", e)
		}
		seen[e] = true
	}
}

func TestEntriesReturnsCopy(t *testing.T) {
	s := newTestStore(t)
	_ = s.Add("a")
	entries := s.Entries()
	entries[0] = "tampered"
	if got := s.Entries()[0]; got != "a" {
		t.Errorf("Entries 返回的切片应为副本，got %q", got)
	}
}
