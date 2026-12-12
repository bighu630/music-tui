package lyrics

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 酷狗歌词接口（匿名、无签名）：
//   - krcs.kugou.com/search 按「歌名 歌手」检索歌词候选；
//   - lyrics.kugou.com/download 用候选 id + accesskey 下载 LRC（base64）。
//
// 两者都无需登录，属于「开放无限制」源，与 lrclib 并发查询。
const (
	kugouSearchBaseURL = "https://krcs.kugou.com"
	kugouLyricBaseURL  = "https://lyrics.kugou.com"
)

// KugouClient 是酷狗歌词客户端（搜索 + 歌词均匿名可用）。
type KugouClient struct {
	searchBaseURL string
	lyricBaseURL  string
	client        *http.Client
}

// NewKugouClient 创建酷狗客户端（官方基地址）。
func NewKugouClient() *KugouClient {
	return NewKugouClientWithBaseURLs(kugouSearchBaseURL, kugouLyricBaseURL)
}

// NewKugouClientWithBaseURLs 创建指向自定义基地址的客户端（测试用）。
func NewKugouClientWithBaseURLs(searchBaseURL, lyricBaseURL string) *KugouClient {
	return &KugouClient{
		searchBaseURL: strings.TrimSuffix(searchBaseURL, "/"),
		lyricBaseURL:  strings.TrimSuffix(lyricBaseURL, "/"),
		client:        &http.Client{Timeout: 10 * time.Second},
	}
}

// Name 实现 cnLyricSource。
func (c *KugouClient) Name() string { return "酷狗" }

// kugouSearchResp 酷狗歌词检索响应。
type kugouSearchResp struct {
	Status     int `json:"status"`
	Candidates []struct {
		ID        string `json:"id"`
		AccessKey string `json:"accesskey"`
		Song      string `json:"song"`
		Singer    string `json:"singer"`
		Duration  int64  `json:"duration"` // 毫秒
	} `json:"candidates"`
}

// Search 检索歌词候选（关键词 = title + artist）。候选 ID 编码为
// "id|accesskey"：酷狗下载歌词必须同时带 accesskey，而 cnSong.ID 是
// 单字符串，故在源内编码、在 Lyric 中拆开（两个字段都不含 "|"）。
func (c *KugouClient) Search(ctx context.Context, title, artist string) ([]cnSong, error) {
	q := url.Values{}
	q.Set("ver", "1")
	q.Set("man", "yes")
	q.Set("client", "mobi")
	q.Set("keyword", strings.TrimSpace(title+" "+artist))
	u := c.searchBaseURL + "/search?" + q.Encode()
	var resp kugouSearchResp
	if err := c.do(ctx, u, &resp); err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		return nil, fmt.Errorf("酷狗歌词搜索失败: status=%d", resp.Status)
	}
	songs := make([]cnSong, 0, len(resp.Candidates))
	for _, s := range resp.Candidates {
		if s.ID == "" || s.AccessKey == "" {
			continue
		}
		songs = append(songs, cnSong{
			ID:       s.ID + "|" + s.AccessKey,
			Title:    s.Song,
			Artist:   s.Singer,
			Duration: float64(s.Duration) / 1000, // 毫秒 → 秒
		})
	}
	return songs, nil
}

// kugouDownloadResp 酷狗歌词下载响应（content 为 base64 LRC）。
type kugouDownloadResp struct {
	Status  int    `json:"status"`
	Fmt     string `json:"fmt"`
	Content string `json:"content"`
}

// Lyric 按候选 ID 取歌词；LRC 无时间轴或为空 → nil（sync-only 规则）。
func (c *KugouClient) Lyric(ctx context.Context, id string) (*Lyrics, error) {
	parts := strings.SplitN(id, "|", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("酷狗候选 ID 非法: %q", id)
	}
	q := url.Values{}
	q.Set("ver", "1")
	q.Set("client", "pc")
	q.Set("id", parts[0])
	q.Set("accesskey", parts[1])
	q.Set("fmt", "lrc")
	q.Set("charset", "utf8")
	u := c.lyricBaseURL + "/download?" + q.Encode()
	var resp kugouDownloadResp
	if err := c.do(ctx, u, &resp); err != nil {
		return nil, err
	}
	if resp.Status != 200 {
		return nil, fmt.Errorf("酷狗歌词下载失败: status=%d", resp.Status)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(resp.Content, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("酷狗歌词解码失败: %w", err)
	}
	return lrcFromText(string(raw)), nil
}

// do 发起 GET 并解码 JSON（响应可能带 UTF-8 BOM，需先剥离）；非 200 报错。
func (c *KugouClient) do(ctx context.Context, u string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", cnUA)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("酷狗请求失败: %s", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	return json.Unmarshal(body, out)
}
