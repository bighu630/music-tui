package lyrics

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"music-tui/logger"
)

// 咪咕歌词接口（匿名）：
//   - app.c.nf.migu.cn MIGUM2.0/search_all.do 搜索歌曲（返回 lyricUrl 直链）；
//   - app.u.nf.migu.cn MIGUM2.0/resourceinfo.do 取详情（length 时长 + lrcUrl）；
//   - lrcUrl 本身可直接 GET 到标准 LRC（d.musicapp.migu.cn 等 OSS 域名）。
//
// 搜索接口不返回时长，而源内候选必须通过时长规则筛选，故 Search 对前
// miguEnrichLimit 个候选补查详情（并发源查询下额外请求可接受）。
const (
	miguSearchBaseURL = "https://app.c.nf.migu.cn"
	miguInfoBaseURL   = "https://app.u.nf.migu.cn"
)

// miguEnrichLimit 每个搜索请求最多补查详情的候选数（控制请求量）。
const miguEnrichLimit = 3

// MiguClient 是咪咕歌词客户端（搜索 + 歌词均匿名可用）。
type MiguClient struct {
	searchBaseURL string
	infoBaseURL   string
	client        *http.Client
}

// NewMiguClient 创建咪咕客户端（官方基地址）。
func NewMiguClient() *MiguClient {
	return NewMiguClientWithBaseURLs(miguSearchBaseURL, miguInfoBaseURL)
}

// NewMiguClientWithBaseURLs 创建指向自定义基地址的客户端（测试用）。
func NewMiguClientWithBaseURLs(searchBaseURL, infoBaseURL string) *MiguClient {
	return &MiguClient{
		searchBaseURL: strings.TrimSuffix(searchBaseURL, "/"),
		infoBaseURL:   strings.TrimSuffix(infoBaseURL, "/"),
		client:        &http.Client{Timeout: 10 * time.Second},
	}
}

// Name 实现 cnLyricSource。
func (c *MiguClient) Name() string { return "咪咕" }

// miguSearchResp 咪咕搜索响应。
type miguSearchResp struct {
	Code string `json:"code"`
	Data struct {
		Result []struct {
			ContentID string `json:"contentId"`
			Name      string `json:"name"`
			LyricURL  string `json:"lyricUrl"`
			Singers   []struct {
				Name string `json:"name"`
			} `json:"singers"`
		} `json:"result"`
	} `json:"songResultData"`
}

// Search 搜索歌曲并补查时长/歌词直链：结果保留有歌词直链的候选，
// ID 即 lrcUrl（Lyric 直接 GET 该地址）。详情补查失败的候选跳过。
func (c *MiguClient) Search(ctx context.Context, title, artist string) ([]cnSong, error) {
	q := url.Values{}
	q.Set("isCopyright", "1")
	q.Set("pageNo", "1")
	q.Set("pageSize", "5")
	q.Set("searchSwitch", `{"song":1}`)
	q.Set("sort", "1")
	q.Set("text", strings.TrimSpace(title+" "+artist))
	u := c.searchBaseURL + "/MIGUM2.0/v1.0/content/search_all.do?" + q.Encode()
	var resp miguSearchResp
	if err := c.do(ctx, u, &resp); err != nil {
		return nil, err
	}
	if resp.Code != "000000" {
		return nil, fmt.Errorf("咪咕搜索失败: code=%s", resp.Code)
	}
	songs := make([]cnSong, 0, len(resp.Data.Result))
	for i, r := range resp.Data.Result {
		if i >= miguEnrichLimit {
			break
		}
		dur, lrcURL, err := c.resource(ctx, r.ContentID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err() // 并发竞争已结束：立刻停止补查
			}
			logger.Debug("咪咕详情查询失败，跳过候选 %q: %v", r.Name, err)
			continue
		}
		if lrcURL == "" {
			lrcURL = r.LyricURL
		}
		if lrcURL == "" {
			continue
		}
		song := cnSong{ID: lrcURL, Title: r.Name, Duration: dur}
		if len(r.Singers) > 0 {
			song.Artist = r.Singers[0].Name
		}
		songs = append(songs, song)
	}
	return songs, nil
}

// miguResourceResp 咪咕资源详情响应。
type miguResourceResp struct {
	Code     string `json:"code"`
	Resource []struct {
		Length string `json:"length"` // "00:04:30"
		LrcURL string `json:"lrcUrl"`
	} `json:"resource"`
}

// resource 查询歌曲详情：返回时长（秒）与歌词直链。
func (c *MiguClient) resource(ctx context.Context, contentID string) (float64, string, error) {
	if contentID == "" {
		return 0, "", fmt.Errorf("contentId 为空")
	}
	q := url.Values{}
	q.Set("resourceId", contentID)
	q.Set("resourceType", "2")
	u := c.infoBaseURL + "/MIGUM2.0/v1.0/content/resourceinfo.do?" + q.Encode()
	var resp miguResourceResp
	if err := c.do(ctx, u, &resp); err != nil {
		return 0, "", err
	}
	if resp.Code != "000000" || len(resp.Resource) == 0 {
		return 0, "", fmt.Errorf("详情接口 code=%s", resp.Code)
	}
	r := resp.Resource[0]
	return parseMiguLength(r.Length), r.LrcURL, nil
}

// Lyric 直接 GET 歌词直链（ID 即 lrcUrl）；无时间轴或为空 → nil。
func (c *MiguClient) Lyric(ctx context.Context, id string) (*Lyrics, error) {
	if !strings.HasPrefix(id, "https://") && !strings.HasPrefix(id, "http://") {
		return nil, fmt.Errorf("咪咕歌词直链非法: %q", id)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", cnUA)
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("咪咕歌词请求失败: %s", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return lrcFromText(string(body)), nil
}

// do 发起 GET 并解码 JSON；非 200 报错。
func (c *MiguClient) do(ctx context.Context, u string, out interface{}) error {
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
		return fmt.Errorf("咪咕请求失败: %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// parseMiguLength 解析 "HH:MM:SS" / "MM:SS" 时长（秒）；非法返回 0。
func parseMiguLength(s string) float64 {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0
	}
	total := 0
	for _, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 0 {
			return 0
		}
		total = total*60 + n
	}
	return float64(total)
}
