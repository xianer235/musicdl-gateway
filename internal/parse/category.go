package parse

import (
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// PlaylistCategories 解析 /music/playlist_categories 页面。
//
// 分类页和歌单页不是同一种结构：分类是一堆 a.category-chip 链接，
// 详情地址放在 href（HTML 属性上下文，& 会被转义成 &amp;），而不是
// 歌单卡片的 onclick="navigateTo(...)"。所以不能复用 Collections，
// 否则永远解析出 0 项（App 表现为「这个平台没有分类」）。
//
// 每个分类归属于一个 .category-source-panel#category-panel-{source}，
// 链接 query 里也带 source，两边都取，优先用链接里的。
func PlaylistCategories(html string) ([]Collection, error) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return nil, err
	}
	panels := doc.Find(".category-source-panel[id^='category-panel-']")
	if panels.Length() == 0 {
		return nil, ErrNoStructure
	}
	var out []Collection
	panels.Each(func(_ int, panel *goquery.Selection) {
		panelSource := strings.TrimPrefix(panel.AttrOr("id", ""), "category-panel-")
		panel.Find("a.category-chip").Each(func(_ int, chip *goquery.Selection) {
			href, ok := chip.Attr("href")
			if !ok {
				return
			}
			name := cleanText(chip.Find(".category-chip-name").First().Text())
			if name == "" {
				name = cleanText(chip.Text())
			}
			if name == "" {
				return
			}
			q, err := url.Parse(href)
			if err != nil {
				return
			}
			v := q.Query()
			id := strings.TrimSpace(v.Get("category_id"))
			if id == "" {
				id = strings.TrimSpace(v.Get("categoryId"))
			}
			// 「全部」在 music-dl 里 href 只有 category_name、没有 category_id。
			// 保留空 ID，让上游各源用自己的兜底（网易云→"全部"、QQ→"10000000"、
			// 咪咕→"华语"）；不能硬塞 name 当 ID，那对 QQ/酷狗的数字 ID 是错的。
			source := strings.TrimSpace(v.Get("source"))
			if source == "" {
				source = panelSource
			}
			group := cleanText(chip.Closest(".category-group").Find(".category-group-title").First().Text())
			out = append(out, Collection{
				ID:          id,
				Source:      source,
				Name:        name,
				Description: group,
				Kind:        "category",
			})
		})
	})
	return out, nil
}
