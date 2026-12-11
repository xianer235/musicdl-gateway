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
		if raw := coverSrc(s); raw != "" {
			c.Cover = raw
			if coverURL != nil {
				c.Cover = coverURL(raw)
			}
		}
		if onclick, ok := s.Attr("onclick"); ok {
			if q := extractNavigateQuery(onclick); q != nil {
				c.ID = q.Get("id")
				c.Source = q.Get("source")
				// 本地歌单链接是 /music/collection?id=...，不带 source 参数。
				if c.Source == "" && strings.Contains(onclick, "collection") {
					c.Source = "local"
				}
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
				// 分类页等卡片没有 creator 参数，别把 DOM 里读到的作者清掉。
				if creator := q.Get("creator"); creator != "" {
					c.Creator = creator
				}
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

// coverSrc 从一张卡片里取封面地址。
//
// 只认 `.playlist-cover img` 的 src 会漏两类页面（2026-12-12 用户反馈
// 「分类歌单点进去没有封面」就是这么来的）：
//   - 懒加载：src 是 1px 的 data: 占位图，真地址在 data-src / data-original；
//   - 模板差异：分类页的卡片没有 .playlist-cover，图直接是卡片里的 <img>，
//     或者写在 .playlist-cover 的 background-image 上。
//
// 顺序：先按封面容器找，再退到卡片里第一张图；每个候选都跳过 data: 占位。
func coverSrc(card *goquery.Selection) string {
	img := card.Find(".playlist-cover img").First()
	if img.Length() == 0 {
		img = card.Find("img").First()
	}
	if img.Length() > 0 {
		for _, attr := range []string{"src", "data-src", "data-original"} {
			v := strings.TrimSpace(img.AttrOr(attr, ""))
			if v == "" || strings.HasPrefix(v, "data:") {
				continue
			}
			return v
		}
	}
	style, ok := card.Find(".playlist-cover").First().Attr("style")
	if !ok {
		return ""
	}
	return cssImageURL(style)
}

// cssImageURL 从 `background-image: url("…")` 里取出地址。
func cssImageURL(style string) string {
	const marker = "url("
	i := strings.Index(style, marker)
	if i < 0 {
		return ""
	}
	rest := style[i+len(marker):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return ""
	}
	return strings.Trim(rest[:end], " \"'")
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
//
// 上游模板把 URL 放在 JS 字符串上下文（onclick="navigateTo('{{ .URL }}')"），
// html/template 会做 JS 转义：& → \u0026、/ → \/、' → \u0027 等。
// 如果直接交给 url.Parse，整条 query 会被当成一个键的值：
// creator="周杰伦\u0026id=123\u0026source=netease..."，ID 和 source 全空，
// 卡片被误判成本地歌单（App 显示「服务器库」）、点开跳到空白歌曲列表。
// 所以先还原 JS 转义，再解析 URL。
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
	// 还原 JS 字符串转义。顺序无关：strings.Replacer 一次性扫描，
	// 不会二次处理替换结果。
	rest = jsContextReplacer.Replace(rest[:end])
	u, err := url.Parse(rest)
	if err != nil {
		return nil
	}
	return u.Query()
}

// jsContextReplacer 覆盖 html/template 在 JS 字符串上下文里的常见转义。
// 上游实际用到的是 \u0026（分隔 query）和 \/（路径斜杠），其余是同一套
// 转义表的成员，一并还原，避免以后模板换个写法又失效。
var jsContextReplacer = strings.NewReplacer(
	`\u0026`, "&", // &
	`\u0027`, "'", // '
	`\u0022`, `"`, // "
	`\u003C`, "<", // <
	`\u003E`, ">", // >
	`\/`, "/",
)

func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(strings.Join(strings.Fields(s), " "))
}
