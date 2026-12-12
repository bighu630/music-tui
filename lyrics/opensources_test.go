package lyrics

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ── 酷狗客户端 ───────────────────────────────────────────────────

// TestKugouSearch 歌词检索：BOM 前缀容错、ID = id|accesskey、毫秒→秒。
func TestKugouSearch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			t.Errorf("path = %q, want /search", r.URL.Path)
		}
		if got := r.URL.Query().Get("keyword"); got != "病态 薛之谦" {
			t.Errorf("keyword = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		// 真实响应带 UTF-8 BOM，必须容错。
		_, _ = w.Write([]byte("\ufeff" + `{"status":200,"candidates":[
			{"id":"854124555","accesskey":"897E42DDFDC841FBCDA72833AF4F72FE","song":"病态","singer":"薛之谦","duration":280500}
		]}`))
	}))
	defer server.Close()

	c := NewKugouClientWithBaseURLs(server.URL, server.URL)
	songs, err := c.Search(context.Background(), "病态", "薛之谦")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(songs) != 1 {
		t.Fatalf("songs = %d, want 1", len(songs))
	}
	if songs[0].ID != "854124555|897E42DDFDC841FBCDA72833AF4F72FE" {
		t.Errorf("ID = %q（应编码 id|accesskey）", songs[0].ID)
	}
	if songs[0].Title != "病态" || songs[0].Artist != "薛之谦" || songs[0].Duration != 280.5 {
		t.Errorf("song = %+v", songs[0])
	}
}

// TestKugouLyric 取词：base64 解码后解析 LRC。
func TestKugouLyric(t *testing.T) {
	lrc := "[00:33.99]这星球像一颗胚胎\n[00:36.00]将我们温柔地覆盖\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			t.Errorf("path = %q, want /download", r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("id") != "854124555" || q.Get("accesskey") != "KEY" || q.Get("fmt") != "lrc" {
			t.Errorf("query = %v", q)
		}
		w.Header().Set("Content-Type", "application/json")
		content := base64.StdEncoding.EncodeToString([]byte(lrc))
		_, _ = fmt.Fprintf(w, `{"status":200,"fmt":"lrc","content":%q}`, content)
	}))
	defer server.Close()

	c := NewKugouClientWithBaseURLs(server.URL, server.URL)
	ly, err := c.Lyric(context.Background(), "854124555|KEY")
	if err != nil {
		t.Fatalf("Lyric: %v", err)
	}
	if len(ly.Lines) != 2 || ly.Lines[0].Text != "这星球像一颗胚胎" {
		t.Errorf("Lines = %+v", ly)
	}
}

// TestKugouLyricBadID 非法候选 ID 直接报错（不发起请求）。
func TestKugouLyricBadID(t *testing.T) {
	c := NewKugouClientWithBaseURLs("http://127.0.0.1:1", "http://127.0.0.1:1")
	if _, err := c.Lyric(context.Background(), "no-accesskey"); err == nil {
		t.Fatal("Lyric(非法 ID) = nil error, want error")
	}
}

// ── 咪咕客户端 ───────────────────────────────────────────────────

// TestMiguSearch 搜索 + 详情补查：时长取 length、ID 为歌词直链。
func TestMiguSearch(t *testing.T) {
	lyricURL := "https://example.com/lrc/1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/MIGUM2.0/v1.0/content/search_all.do":
			if got := r.URL.Query().Get("text"); got != "病态 薛之谦" {
				t.Errorf("text = %q", got)
			}
			_, _ = w.Write([]byte(`{"code":"000000","songResultData":{"result":[
				{"contentId":"600902000006889366","name":"病态","lyricUrl":"` + lyricURL + `","singers":[{"name":"薛之谦"}]},
				{"contentId":"2","name":"病态 (Live)","lyricUrl":"https://example.com/lrc/2","singers":[{"name":"薛之谦"}]}
			]}}`))
		case "/MIGUM2.0/v1.0/content/resourceinfo.do":
			id := r.URL.Query().Get("resourceId")
			length := "00:04:40"
			if id == "2" {
				length = "00:05:00"
			}
			_, _ = w.Write([]byte(`{"code":"000000","resource":[{"length":"` + length + `","lrcUrl":"` + lyricURL + `"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	c := NewMiguClientWithBaseURLs(server.URL, server.URL)
	songs, err := c.Search(context.Background(), "病态", "薛之谦")
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(songs) != 2 {
		t.Fatalf("songs = %d, want 2", len(songs))
	}
	if songs[0].ID != lyricURL {
		t.Errorf("ID = %q, want 歌词直链", songs[0].ID)
	}
	if songs[0].Duration != 280 {
		t.Errorf("Duration = %v, want 280（00:04:40）", songs[0].Duration)
	}
	if songs[0].Title != "病态" || songs[0].Artist != "薛之谦" {
		t.Errorf("song = %+v", songs[0])
	}
}

// TestMiguLyric 直链取词。
func TestMiguLyric(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("[00:01.00]第一行\n[00:02.00]第二行\n"))
	}))
	defer srv.Close()

	c := NewMiguClient()
	ly, err := c.Lyric(context.Background(), srv.URL+"/lrc")
	if err != nil {
		t.Fatalf("Lyric: %v", err)
	}
	if len(ly.Lines) != 2 || ly.Lines[1].Text != "第二行" {
		t.Errorf("Lines = %+v", ly)
	}
}

// TestMiguLyricBadURL 非 http(s) 直链报错。
func TestMiguLyricBadURL(t *testing.T) {
	c := NewMiguClient()
	if _, err := c.Lyric(context.Background(), "file:///etc/passwd"); err == nil {
		t.Fatal("Lyric(非 http 直链) = nil error, want error")
	}
}

// TestParseMiguLength "HH:MM:SS" / "MM:SS" / 非法输入。
func TestParseMiguLength(t *testing.T) {
	cases := map[string]float64{
		"00:04:30": 270,
		"4:30":     270,
		"01:00:00": 3600,
		"":         0,
		"bad":      0,
		"1:2:x":    0,
	}
	for in, want := range cases {
		if got := parseMiguLength(in); got != want {
			t.Errorf("parseMiguLength(%q) = %v, want %v", in, got, want)
		}
	}
}

// ── lyrics.ovh 客户端（纯文本） ──────────────────────────────────

func TestLyricsOvhPlain(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// PathEscape 后中文路径按 %XX 编码。
		if r.URL.EscapedPath() != "/v1/%E5%86%B7%E7%8E%A9/%E8%8D%92%E9%87%8E%E8%A1%8C%E8%B5%B0" {
			t.Errorf("path = %q", r.URL.EscapedPath())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lyrics":"Paroles de la chanson 荒野行走 par Coldplay\n\n第一行\n第二行\n"}`))
	}))
	defer server.Close()

	c := NewLyricsOvhClientWithBaseURL(server.URL)
	lines, err := c.Plain(context.Background(), "荒野行走", "冷玩")
	if err != nil {
		t.Fatalf("Plain: %v", err)
	}
	if len(lines) != 2 || lines[0] != "第一行" || lines[1] != "第二行" {
		t.Errorf("lines = %v（应过滤版权行与空行）", lines)
	}
}

// TestLyricsOvhNotFound 404 / error 字段 → (nil, nil)（无歌词不报错）。
func TestLyricsOvhNotFound(t *testing.T) {
	for _, handler := range []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) },
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"error":"No lyrics found"}`))
		},
	} {
		server := httptest.NewServer(http.HandlerFunc(handler))
		c := NewLyricsOvhClientWithBaseURL(server.URL)
		if lines, err := c.Plain(context.Background(), "x", "y"); err != nil || lines != nil {
			t.Errorf("未命中 = %v, %v, want nil, nil", lines, err)
		}
		server.Close()
	}
}

// TestPlainLinesFromText 纯文本行清洗（去空行、去版权行、保留正文）。
func TestPlainLinesFromText(t *testing.T) {
	got := plainLinesFromText("\n a \r\n\nPAROLES DE LA CHANSON x\nb\n")
	if strings.Join(got, "|") != "a|b" {
		t.Errorf("got %v", got)
	}
}
