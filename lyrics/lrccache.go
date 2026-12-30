package lyrics

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// lrcCache 是拉取到的歌词本地缓存（AI 增强路径专用）：
// 文件名 = 清洗后的 "title-artist" + ".lrc"（纯 LRC 文本），命中直接
// 读文件、不发 lrclib 请求。只缓存带时间轴的同步歌词（本项目不采用
// 纯文本歌词）。
type lrcCache struct {
	dir string
}

// newLRCCache 创建歌词缓存目录，并清理旧版本遗留的纯文本缓存
// （*.txt，sync-only 规则前产生；Get 已不识别，删掉避免永久残留）。
func newLRCCache(dir string) (*lrcCache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建歌词缓存目录: %w", err)
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".txt") {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	return &lrcCache{dir: dir}, nil
}

// Get 按 title/artist 查询缓存歌词；未命中返回 false。
func (c *lrcCache) Get(title, artist string) (*Lyrics, bool) {
	base := c.baseName(title, artist)
	data, err := os.ReadFile(filepath.Join(c.dir, base+".lrc"))
	if err != nil {
		return nil, false
	}
	if ly, err := ParseLRC(data); err == nil && len(ly.Lines) > 0 {
		return ly, true
	}
	return nil, false
}

// Put 缓存歌词（序列化为 LRC 文本，毫秒精度，ParseLRC 可无损回读）；
// 无同步行不写文件。
func (c *lrcCache) Put(title, artist string, ly *Lyrics) {
	if ly == nil || ly.Plain || len(ly.Lines) == 0 {
		return
	}
	base := c.baseName(title, artist)
	var sb strings.Builder
	for _, ln := range ly.Lines {
		fmt.Fprintf(&sb, "[%02d:%02d.%03d]%s\n",
			int(ln.Time)/60, int(ln.Time)%60, millis(ln.Time), ln.Text)
	}
	_ = writeFileIfChanged(filepath.Join(c.dir, base+".lrc"), sb.String())
}

// Delete 删除指定 title/artist 的歌词缓存文件；文件不存在视为成功。
func (c *lrcCache) Delete(title, artist string) error {
	if c == nil {
		return nil
	}
	err := os.Remove(filepath.Join(c.dir, c.baseName(title, artist)+".lrc"))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除歌词缓存: %w", err)
	}
	return nil
}

// rewriteIfExists 把歌词内容的改写写回本地 LRC 缓存文件（时间偏移持久化）：
// 仅当缓存文件已存在（Get 命中，如曾落盘的 AI 结果）才复用 Put 序列化覆盖；
// 文件不存在时直接返回，绝不创建新文件（确定性路径的歌词不落盘，偏移只在内存）。
// nil/空 Lines 由 Put 的既有守卫拦截。
func (c *lrcCache) rewriteIfExists(title, artist string, ly *Lyrics) {
	if c == nil || ly == nil || len(ly.Lines) == 0 {
		return
	}
	if _, ok := c.Get(title, artist); !ok {
		return
	}
	c.Put(title, artist, ly)
}

// millis 取秒的小数部分毫秒（0-999），round 消除浮点噪声。
func millis(t float64) int {
	return int(math.Round((t - math.Floor(t)) * 1000))
}

// writeFileIfChanged 仅在内容变化时写文件（幂等重复缓存不触发 IO）。
func writeFileIfChanged(path, content string) error {
	if data, err := os.ReadFile(path); err == nil && string(data) == content {
		return nil
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// unsafeNameRe 文件名不安全字符（跨平台路径分隔符/通配符/控制字符）。
var unsafeNameRe = regexp.MustCompile(`[\\/:*?"<>|\x00-\x1f]`)

// unsafeEdgeRe 文件名首尾不安全字符（点 = 隐藏文件、空格 = 不可见后缀）。
var unsafeEdgeRe = regexp.MustCompile(`^[.\s]+|[.\s]+$`)

// maxNameBytes 文件名主干最大字节数：留出后缀（.lrc）空间，
// 保证含后缀全长 < 255 字节（主流文件系统上限）。
const maxNameBytes = 200

// baseName 生成缓存文件名主干：清洗 + 按字节截断（不切断多字节
// 字符）；结果为空时回落 "unknown"。
func (c *lrcCache) baseName(title, artist string) string {
	name := unsafeNameRe.ReplaceAllString(strings.TrimSpace(title)+"-"+strings.TrimSpace(artist), "-")
	name = unsafeEdgeRe.ReplaceAllString(name, "")
	budget := maxNameBytes
	var sb strings.Builder
	for _, r := range name {
		if sb.Len()+len(string(r)) > budget {
			break
		}
		sb.WriteRune(r)
	}
	name = strings.TrimSpace(sb.String())
	if name == "" || name == "-" {
		name = "unknown"
	}
	return name
}
