package lyrics

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// lyricsOvhBaseURL lyrics.ovh 公开接口基地址（匿名、无 key、纯文本歌词）。
const lyricsOvhBaseURL = "https://api.lyrics.ovh"

// LyricsOvhClient 是 lyrics.ovh 客户端：按 artist/title 取纯文本歌词
// （无时间轴）。属于「开放无限制」源，作为纯文本兜底在同步源全部
// 未命中后查询（见 MultiClient.Fetch）。
type LyricsOvhClient struct {
	baseURL string
	client  *http.Client
}

// NewLyricsOvhClient 创建 lyrics.ovh 客户端（官方基地址）。
func NewLyricsOvhClient() *LyricsOvhClient {
	return NewLyricsOvhClientWithBaseURL(lyricsOvhBaseURL)
}

// NewLyricsOvhClientWithBaseURL 创建指向自定义基地址的客户端（测试用）。
func NewLyricsOvhClientWithBaseURL(baseURL string) *LyricsOvhClient {
	return &LyricsOvhClient{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

// Name 实现 plainLyricSource。
func (c *LyricsOvhClient) Name() string { return "lyrics.ovh" }

// lyricsOvhResp lyrics.ovh 响应：命中时 Lyrics 有值，未命中时 Error 有值。
type lyricsOvhResp struct {
	Lyrics string `json:"lyrics"`
	Error  string `json:"error"`
}

// Plain 返回纯文本歌词行；未找到返回 (nil, nil)（与其他源的
// 「无歌词不报错」语义一致），网络/服务端错误返回 error。
func (c *LyricsOvhClient) Plain(ctx context.Context, title, artist string) ([]string, error) {
	title = strings.TrimSpace(title)
	artist = strings.TrimSpace(artist)
	if title == "" {
		return nil, nil
	}
	u := c.baseURL + "/v1/" + url.PathEscape(artist) + "/" + url.PathEscape(title)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", cnUA)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lyrics.ovh 请求失败: %s", resp.Status)
	}
	var r lyricsOvhResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, fmt.Errorf("解析 lyrics.ovh 响应: %w", err)
	}
	if r.Error != "" {
		return nil, nil
	}
	return plainLinesFromText(r.Lyrics), nil
}

// plainLinesFromText 把纯文本歌词切成行：去空白/空行；lyrics.ovh 常在首行
// 附法语版权说明（"Paroles de la chanson ... par ..."），一并过滤。
func plainLinesFromText(text string) []string {
	var out []string
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" {
			continue
		}
		if strings.HasPrefix(strings.ToLower(line), "paroles de la chanson") {
			continue
		}
		out = append(out, line)
	}
	return out
}
