// Package parse 把 music-dl 的 HTML 页面解析成统一 JSON。
//
// 上游页面是 Gin 模板渲染的，歌曲信息不藏在文本节点里，而是全放在
// li.song-card 的 data-* 属性上。这样比按 CSS 类名找标题/歌手稳得多：
// 后端改样式不影响 data 属性，只有改数据结构才会失效。
//
// 结构对不上时返回 ErrNoStructure（由 server 层翻成 424），
// 绝不返回空数组——空数组会让 App 以为"真的没搜到"。
package parse

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// ErrNoStructure 表示页面里找不到预期的容器，即上游改版或返回了错误页。
var ErrNoStructure = errors.New("页面结构与预期不符")

// Song 是 02 文档 A 节约定的统一歌曲对象。
// 字段顺序与 JSON 输出一致，方便 App 侧直接映射。
type Song struct {
	ID          string         `json:"id"`
	Source      string         `json:"source"`
	Title       string         `json:"title"`
	Artist      string         `json:"artist"`
	Album       string         `json:"album"`
	Duration    int            `json:"duration"`
	Cover       string         `json:"cover"`
	Extra       map[string]any `json:"extra,omitempty"`
	Bitrate     string         `json:"bitrate,omitempty"`
	PreviewOnly bool           `json:"previewOnly"`
	URL         string         `json:"url,omitempty"` // 原始页面链接，App 可展示"打开原页面"
}

// SongPage 是带分页信息的歌曲列表。
type SongPage struct {
	Songs      []Song `json:"songs"`
	Total      int    `json:"total"`
	Page       int    `json:"page"`
	PageSize   int    `json:"pageSize"`
	TotalPages int    `json:"totalPages"`
	HasMore    bool   `json:"hasMore"`
}

// Songs 从 HTML 里解析出 li.song-card 列表。
//
// coverURL 是回调函数，把上游封面地址转成网关代理地址；传 nil 则保留原值。
// 之所以用回调而不是在这里拼：网关地址要用对外域名（反代场景），只有 server 层知道。
func Songs(html string, coverURL func(string) string) ([]Song, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, httpx.ErrUpstreamParseFailed.Wrap(err)
	}

	var songs []Song
	doc.Find("li.song-card").Each(func(_ int, s *goquery.Selection) {
		id, ok := s.Attr("data-id")
		if !ok || id == "" {
			return
		}
		song := Song{
			ID:     id,
			Source: attr(s, "data-source"),
			Title:  attr(s, "data-name"),
			Artist: attr(s, "data-artist"),
			Album:  attr(s, "data-album"),
		}
		if v := attr(s, "data-duration"); v != "" {
			song.Duration, _ = strconv.Atoi(v)
		}
		if v := attr(s, "data-cover"); v != "" && coverURL != nil {
			song.Cover = coverURL(v)
		} else {
			song.Cover = v
		}
		if v := attr(s, "data-extra"); v != "" {
			var extra map[string]any
			if json.Unmarshal([]byte(v), &extra) == nil {
				song.Extra = extra
				// 上游把码率放在 extra 里，提到顶层方便 App 显示。
				if b, ok := extra["bitrate"]; ok {
					song.Bitrate = toString(b)
				}
				if p, ok := extra["preview_only"]; ok {
					song.PreviewOnly = p == true || p == "true" || p == "1"
				}
			}
		}
		if a, ok := s.Find("a.song-title-link").Attr("href"); ok {
			song.URL = a
		}
		songs = append(songs, song)
	})

	return songs, nil
}

// SongsStrict 与 Songs 相同，但页面里明明有结果容器却解析不出任何歌曲时报错。
// 用于搜索/榜单详情：这些页面有结果就必然有 li.song-card，一条都没有说明结构变了。
// 注意：真正的"搜不到"页面没有 ul.result-list，由调用方区分。
func SongsStrict(html string, coverURL func(string) string) ([]Song, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, httpx.ErrUpstreamParseFailed.Wrap(err)
	}
	if doc.Find("ul.result-list").Length() == 0 {
		return nil, ErrNoStructure
	}
	return Songs(html, coverURL)
}

func attr(s *goquery.Selection, name string) string {
	v, _ := s.Attr(name)
	return strings.TrimSpace(v)
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	default:
		return ""
	}
}
