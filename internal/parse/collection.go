package parse

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// Collection 是歌单/专辑卡片的统一形状（A4/A5/A6/A7 复用）。
type Collection struct {
	ID          string `json:"id"`
	Source      string `json:"source"`
	Name        string `json:"name"`
	Cover       string `json:"cover"`
	Creator     string `json:"creator"`
	TrackCount  int    `json:"trackCount"`
	Description string `json:"description,omitempty"`
	Kind        string `json:"kind,omitempty"` // playlist | album | toplist
}

// ToplistGroup 是榜单列表的一个平台分组（A2）。
type ToplistGroup struct {
	Source string        `json:"source"`
	Name   string        `json:"name"`
	Items  []ToplistItem `json:"items"`
}

// ToplistItem 是单个榜单。
type ToplistItem struct {
	ID              string `json:"id"`
	Source          string `json:"source"`
	Name            string `json:"name"`
	Cover           string `json:"cover,omitempty"`
	UpdateFrequency string `json:"updateFrequency,omitempty"`
}

// Collections 解析 .playlist-card 网格。
//
// 详情链接在 onclick="navigateTo('/music/playlist?id=...&source=...')" 里，
// 从 URL 的 query 提取 id/source 比从按钮 data 属性取更通用（榜单卡片也走这套）。
func Collections(html string, coverURL func(string) string) ([]Collection, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, err
	}
	var out []Collection
	doc.Find(".playlist-card").Each(func(_ int, s *goquery.Selection) {
		c := Collection{
			Name: strings.TrimSpace(s.Find(".playlist-title").First().Text()),
		}
		// author 行第一个 .playlist-author 是创建者
		if a := s.Find(".playlist-author").First().Text(); a != "" {
			c.Creator = cleanText(a)
		}
		if img, ok := s.Find(".playlist-cover img").Attr("src"); ok {
			c.Cover = img
			if coverURL != nil {
				c.Cover = coverURL(img)
			}
		}
		if onclick, ok := s.Attr("onclick"); ok {
			if q := extractNavigateQuery(onclick); q != nil {
				c.ID = q.Get("id")
				c.Source = q.Get("source")
				c.Description = q.Get("description")
				// 上游把封面原始地址写进 onclick 的 cover 参数，而 img src 已经被
				// coverURL 转成网关代理路径。这里不能直接用原始地址覆盖，否则
				// 客户端拿到绝对 URL 后无法签名、封面全空。只有 img 没取到封面
				// 时才用 onclick 的参数兜底，并且同样转成代理路径。
				if raw := q.Get("cover"); raw != "" && c.Cover == "" {
					c.Cover = raw
					if coverURL != nil {
						c.Cover = coverURL(raw)
					}
				}
				c.Creator = q.Get("creator")
				if n := q.Get("track_count"); n != "" {
					c.TrackCount, _ = strconv.Atoi(n)
				}
			}
		}
		// 本地歌单的 id 在编辑按钮上，onclick 是 /collection?id=...
		if c.ID == "" {
			if onclick, ok := s.Attr("onclick"); ok {
				if q := extractNavigateQuery(onclick); q != nil {
					c.ID = q.Get("id")
					c.Source = "local"
				}
			}
		}
		out = append(out, c)
	})
	return out, nil
}

// Toplists 解析 /toplists 页面的平台 tab + 榜单卡片。
//
// 模板结构：每个平台一个 .category-source-panel#toplist-panel-{source}，
// 面板内部若干 a.toplist-card，href=/music/toplist_songs?source=...&toplist_id=...
func Toplists(html string, coverURL func(string) string) ([]ToplistGroup, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, err
	}
	if doc.Find(".toplist-panel").Length() == 0 {
		return nil, ErrNoStructure
	}
	var groups []ToplistGroup
	// 平台分组是内部的 .category-source-panel，id 形如 toplist-panel-netease；
	// 外层 .toplist-panel 只是 section 的样式类，上面没有平台信息。
	doc.Find(".category-source-panel[id^='toplist-panel-']").Each(func(_ int, panel *goquery.Selection) {
		group := ToplistGroup{}
		if id, ok := panel.Attr("id"); ok {
			group.Source = strings.TrimPrefix(id, "toplist-panel-")
		}
		// tab 里的显示名
		if tab := doc.Find(`.category-source-tab[data-target="toplist-panel-` + group.Source + `"] .category-source-tab-name`).First(); tab.Length() > 0 {
			group.Name = strings.TrimSpace(tab.Text())
		}
		if group.Name == "" {
			group.Name = group.Source
		}
		panel.Find("a.toplist-card").Each(func(_ int, card *goquery.Selection) {
			item := ToplistItem{
				Name:   strings.TrimSpace(card.Find(".toplist-title").Text()),
				Source: group.Source,
			}
			if href, ok := card.Attr("href"); ok {
				if q, err := url.Parse(href); err == nil {
					v := q.Query()
					item.ID = v.Get("toplist_id")
					if s := v.Get("source"); s != "" {
						item.Source = s
					}
					item.UpdateFrequency = v.Get("update_frequency")
					item.Cover = v.Get("cover")
					if item.Cover != "" && coverURL != nil {
						item.Cover = coverURL(item.Cover)
					}
				}
			}
			if img, ok := card.Find(".toplist-cover img").Attr("src"); ok && item.Cover == "" {
				item.Cover = img
				if coverURL != nil {
					item.Cover = coverURL(img)
				}
			}
			group.Items = append(group.Items, item)
		})
		groups = append(groups, group)
	})
	return groups, nil
}

// extractNavigateQuery 从 onclick="navigateTo('/music/playlist?...')" 里取 query。
func extractNavigateQuery(onclick string) url.Values {
	start := strings.Index(onclick, "navigateTo(")
	if start < 0 {
		return nil
	}
	rest := onclick[start+len("navigateTo("):]
	quote := byte(0)
	if len(rest) > 0 && (rest[0] == '\'' || rest[0] == '"') {
		quote = rest[0]
		rest = rest[1:]
	}
	end := len(rest)
	for i := range rest {
		ch := rest[i]
		if quote != 0 && ch == quote {
			end = i
			break
		}
		if quote == 0 && (ch == '\'' || ch == '"') {
			end = i
			break
		}
	}
	u, err := url.Parse(rest[:end])
	if err != nil {
		return nil
	}
	return u.Query()
}

func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}
