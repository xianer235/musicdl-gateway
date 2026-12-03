package parse

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// PageMeta 是 music-dl 页面模板里注入的分页信息。
type PageMeta struct {
	Total      int
	Page       int
	PageSize   int
	TotalPages int
}

var (
	reSummary = regexp.MustCompile(`当前第\s*(\d+)\s*/\s*(\d+)\s*页，显示\s*(\d+)\s*-\s*(\d+)\s*/\s*(\d+)`)
	reCount   = regexp.MustCompile(`找到\s*(\d+)\s*首歌曲`)
)

// PageInfo 从 HTML 的 .page-summary / .result-count 里提取分页信息。
// 两个都没匹配到时返回零值，调用方据此走默认分页，不要当错误。
func PageInfo(html string) PageMeta {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return PageMeta{}
	}
	var m PageMeta
	if text := strings.TrimSpace(doc.Find(".page-summary").First().Text()); text != "" {
		if xs := reSummary.FindStringSubmatch(text); len(xs) == 6 {
			m.Page, _ = strconv.Atoi(xs[1])
			m.TotalPages, _ = strconv.Atoi(xs[2])
			start, _ := strconv.Atoi(xs[3])
			end, _ := strconv.Atoi(xs[4])
			m.Total, _ = strconv.Atoi(xs[5])
			if end >= start {
				m.PageSize = end - start + 1
			}
		}
	}
	if m.Total == 0 {
		if text := doc.Find(".result-count .count").First().Text(); text != "" {
			m.Total, _ = strconv.Atoi(strings.TrimSpace(text))
		}
	}
	if m.Total > 0 && m.PageSize == 0 && m.TotalPages > 0 {
		m.PageSize = (m.Total + m.TotalPages - 1) / m.TotalPages
	}
	return m
}
