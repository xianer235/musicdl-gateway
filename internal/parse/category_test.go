package parse

import (
	"errors"
	"os"
	"testing"
)

// 真实 music-dl 分类页形态：a.category-chip 的 href 在 HTML 属性上下文，
// & 被转义成 &amp;；来源由外层 panel 的 id 和 query 共同给出。
const samplePlaylistCategories = `<section class="category-panel">
 <div class="category-source-tabs" role="tablist">
  <button class="category-source-tab" data-target="category-panel-netease"><span class="category-source-tab-name">网易云音乐</span></button>
 </div>
 <div class="category-source-panels">
  <div class="category-source-panel is-active" id="category-panel-netease" role="tabpanel">
   <div class="category-group">
    <div class="category-group-title"><span>热门</span></div>
    <div class="category-chip-list">
     <a class="category-chip is-hot" href="/music/category_playlists?category_id=10001&amp;category_name=%E5%85%A8%E9%83%A8&amp;source=netease" onclick="event.preventDefault(); navigateTo(this.href)"><span class="category-chip-name">全部</span><span class="category-chip-tag">HOT</span></a>
     <a class="category-chip" href="/music/category_playlists?category_id=10002&amp;category_name=%E6%B5%81%E8%A1%8C&amp;source=netease" onclick="event.preventDefault(); navigateTo(this.href)"><span class="category-chip-name">流行</span></a>
    </div>
   </div>
  </div>
 </div>
</section>`

func TestPlaylistCategories(t *testing.T) {
	items, err := PlaylistCategories(samplePlaylistCategories)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("want 2 categories, got %d: %+v", len(items), items)
	}
	want := []Collection{
		{ID: "10001", Source: "netease", Name: "全部", Description: "热门", Kind: "category"},
		{ID: "10002", Source: "netease", Name: "流行", Description: "热门", Kind: "category"},
	}
	for i, w := range want {
		if items[i].ID != w.ID || items[i].Source != w.Source || items[i].Name != w.Name || items[i].Description != w.Description || items[i].Kind != w.Kind {
			t.Errorf("item[%d] = %+v, want %+v", i, items[i], w)
		}
	}
}

// 上游改版 / 返回错误页时不能静默返回空列表，否则 App 只会显示
// 「这个平台没有分类」，看不出是网关解析失效。
func TestPlaylistCategoriesNoStructure(t *testing.T) {
	_, err := PlaylistCategories(`<html><body><h1>服务不可用</h1></body></html>`)
	if !errors.Is(err, ErrNoStructure) {
		t.Fatalf("want ErrNoStructure, got %v", err)
	}
}

// 回归：分类页没有 .playlist-card，复用 Collections 会得到 0 项。
func TestPlaylistCategoriesNotCollectionCards(t *testing.T) {
	items, err := Collections(samplePlaylistCategories, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("Collections should not match category chips, got %d", len(items))
	}
}

// 端到端回归：用 music-dl 真实模板 + 真实 URL 构造逻辑渲染出的页面。
// 关键点是「全部」分类的 href 只有 category_name、没有 category_id——
// 这一项必须保留（ID 允许为空，由上游兜底），否则 App 里会少一个分类。
func TestPlaylistCategoriesRealRender(t *testing.T) {
	b, err := os.ReadFile("testdata/playlist_categories_real.html")
	if err != nil {
		t.Fatal(err)
	}
	items, err := PlaylistCategories(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 5 {
		t.Fatalf("真实渲染有 5 个分类，解析出 %d 个：%+v", len(items), items)
	}
	// 两个平台的「全部」都必须是空 ID + 有名字，不能丢、也不能拿 name 当 ID。
	allCount := 0
	for _, it := range items {
		if it.Name == "全部" {
			allCount++
			if it.ID != "" {
				t.Errorf("「全部」的 ID 应为空交给上游兜底，实际 %q", it.ID)
			}
			if it.Source == "" {
				t.Error("「全部」必须有平台来源")
			}
		}
	}
	if allCount != 2 {
		t.Errorf("应有网易云 + QQ 两个「全部」，实际 %d", allCount)
	}
	// 数字 ID 的普通分类不能被 name 覆盖。
	for _, it := range items {
		if it.Name == "华语" && it.ID != "5" {
			t.Errorf("QQ「华语」ID 应为 5，实际 %q", it.ID)
		}
		if it.Name == "流行" && it.ID != "流行" {
			t.Errorf("网易云「流行」ID 应为「流行」，实际 %q", it.ID)
		}
	}
}
