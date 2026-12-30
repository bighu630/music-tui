package lyrics

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// aiCache 是 AI 识别结果的 JSONL 缓存（内存 map + 文件追加持久化）。
// 负缓存（is_song=false）同样入库：同一标题不再重复调用 AI 烧钱。
// 损坏行加载时跳过并原子重写文件；追加写失败仅影响持久化，不阻塞
// 本次会话命中（缓存是增强功能，绝不影响主流程）。
type aiCache struct {
	path     string
	mu       sync.Mutex
	m        map[string]AIResult
	inflight map[string]chan struct{} // 识别进行中的 key → 完成信号（single-flight）
}

// aiCacheLine 是 JSONL 单行格式。
type aiCacheLine struct {
	Key    string `json:"key"`
	IsSong bool   `json:"is_song"`
	Title  string `json:"title"`
	Artist string `json:"artist"`
}

// newAICache 创建并加载缓存：目录自动创建，损坏行跳过，若存在损坏行
// 则清理重写文件。
func newAICache(path string) (*aiCache, error) {
	c := &aiCache{path: path, m: make(map[string]AIResult), inflight: make(map[string]chan struct{})}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建 AI 缓存目录: %w", err)
	}
	dropped, err := c.load()
	if err != nil {
		return nil, err
	}
	if dropped > 0 {
		if err := c.rewrite(); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// maxCacheLine 单行最大字节数（正常行 <1KB；超长视为损坏）。
const maxCacheLine = 1024 * 1024

// errLineTooLong 行超长：整行已丢弃，流位置已越过该行（可继续读取）。
var errLineTooLong = errors.New("cache line too long")

// readLine 从 reader 读一行（含结尾 \n）：超长行整行丢弃并返回
// errLineTooLong（不中断后续行读取）；EOF 时返回已读内容与 io.EOF。
func readLine(br *bufio.Reader) (string, error) {
	var sb []byte
	for {
		frag, err := br.ReadSlice('\n')
		sb = append(sb, frag...)
		switch {
		case err == nil:
			return string(sb), nil
		case errors.Is(err, bufio.ErrBufferFull):
			if len(sb) > maxCacheLine {
				// 丢弃整行：继续读到换行或 EOF
				for errors.Is(err, bufio.ErrBufferFull) {
					_, err = br.ReadSlice('\n')
				}
				if err == nil || errors.Is(err, io.EOF) {
					return "", errLineTooLong
				}
				return "", err
			}
			continue
		case errors.Is(err, io.EOF):
			return string(sb), io.EOF // 末行无换行
		default:
			return "", err
		}
	}
}

// load 读入全部行，返回跳过的损坏行数。超长行/坏 JSON 行整行丢弃
// 但**不中断后续行读取**（回归：TestAICacheHugeLineSkipped——[好, 超长, 好]
// 三行文件重写后两个好行都必须保留）。
func (c *aiCache) load() (int, error) {
	f, err := os.Open(c.path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("读取 AI 缓存: %w", err)
	}
	defer f.Close()
	dropped := 0
	br := bufio.NewReader(f)
	for {
		line, err := readLine(br)
		if line != "" {
			line = strings.TrimSpace(line)
			var rec aiCacheLine
			if json.Unmarshal([]byte(line), &rec) != nil || rec.Key == "" {
				dropped++
			} else {
				c.m[rec.Key] = AIResult{IsSong: rec.IsSong, Title: rec.Title, Artist: rec.Artist}
			}
		}
		switch {
		case err == nil:
			continue
		case errors.Is(err, errLineTooLong):
			dropped++
			continue
		case errors.Is(err, io.EOF):
			return dropped, nil
		default:
			return 0, fmt.Errorf("扫描 AI 缓存: %w", err)
		}
	}
}

// Get 按 key 查询；未命中返回 false。
func (c *aiCache) Get(key string) (AIResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.m[key]
	return r, ok
}

// Begin 在**同一锁内**完成「查缓存 + 登记 in-flight」（杜绝查-登窗口的
// 重复调用）：ok=true → 缓存已命中直接使用；wait!=nil → 已有执行者在
// 跑，等待其完成信号；否则本调用者为执行者（需 defer End）。
func (c *aiCache) Begin(key string) (r AIResult, ok bool, wait <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.m[key]; ok {
		return r, true, nil
	}
	if ch, ok := c.inflight[key]; ok {
		return AIResult{}, false, ch
	}
	ch := make(chan struct{})
	c.inflight[key] = ch
	return AIResult{}, false, nil
}

// End 结束识别并释放等待者（执行者 defer 调用）。
func (c *aiCache) End(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch, ok := c.inflight[key]; ok {
		close(ch)
		delete(c.inflight, key)
	}
}

// Put 存入结果（内存 + 追加文件一行）；同键已存在时不覆盖不追加
// （首次结果为准）。
func (c *aiCache) Put(key string, r AIResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[key]; ok {
		return
	}
	c.m[key] = r
	// 持久化失败仅丢弃该行（下次启动重新识别），不影响本次运行
	_ = c.appendLine(key, r)
}

// Set 覆盖存入结果（内存 + 原子重写文件）：手动指定歌名/歌手或强制重新
// 识别时使用，新结果必须覆盖旧缓存（Put 的首次结果优先语义不适用）。
func (c *aiCache) Set(key string, r AIResult) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = r
	return c.rewrite()
}

// Delete 删除指定 key 的缓存条目并原子重写文件；不存在时 no-op。
func (c *aiCache) Delete(key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[key]; !ok {
		return nil
	}
	delete(c.m, key)
	return c.rewrite()
}

// appendLine 追加一行 JSONL。
func (c *aiCache) appendLine(key string, r AIResult) error {
	data, err := json.Marshal(aiCacheLine{Key: key, IsSong: r.IsSong, Title: r.Title, Artist: r.Artist})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(c.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(data, '\n'))
	return err
}

// rewrite 用内存内容原子重写文件（清理加载时发现的损坏行）。
func (c *aiCache) rewrite() error {
	f, err := os.CreateTemp(filepath.Dir(c.path), ".ai-cache-*")
	if err != nil {
		return fmt.Errorf("创建 AI 缓存临时文件: %w", err)
	}
	tmp := f.Name()
	for key, r := range c.m {
		data, err := json.Marshal(aiCacheLine{Key: key, IsSong: r.IsSong, Title: r.Title, Artist: r.Artist})
		if err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}
		if _, err := f.Write(append(data, '\n')); err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, c.path)
}

// aiCacheKey 规范化 AI 缓存键：title/artist 折叠空白（换行/制表/连续
// 空格统一为单空格）后以长度前缀编码连接——同一视频标题的任何空白写法
// 命中同一缓存项；长度前缀保证 title 与 artist 中的 "|" 字符不会造成
// 键碰撞（回归：TestAICacheKeyNoCollision）。
func aiCacheKey(title, artist string) string {
	norm := func(s string) string {
		return strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	}
	t, a := norm(title), norm(artist)
	return strconv.Itoa(len([]rune(t))) + ":" + t + "|" + strconv.Itoa(len([]rune(a))) + ":" + a
}
