package parse

import "testing"

const samplePlaylists = `<div class="playlist-grid-container">
<div class="playlist-card" onclick="navigateTo('/music/playlist?id=123&amp;source=netease&amp;name=%E6%97%A5%E6%8E%A8&amp;cover=https%3A%2F%2Fimg.example.com%2Fc.jpg&amp;creator=%E7%BD%91%E6%98%93%E4%BA%91&amp;track_count=30')">
 <div class="playlist-cover"><img src="https://img.example.com/c.jpg"></div>
 <div class="playlist-meta">
  <div class="playlist-title">日推</div>
  <div class="playlist-author"><i class="fa-regular fa-user"></i> 网易云</div>
  <div class="playlist-count">共 30 首</div>
 </div>
</div>
<div class="playlist-card" onclick="navigateTo('/music/collection?id=42')">
 <div class="playlist-title">我的自建歌单</div>
</div>
</div>`

func TestCollections(t *testing.T) {
	items, err := Collections(samplePlaylists, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 {
		t.Fatalf("want 2, got %d", len(items))
	}
	if items[0].ID != "123" || items[0].Source != "netease" || items[0].Name != "日推" {
		t.Errorf("在线歌单解析错误: %+v", items[0])
	}
	if items[0].TrackCount != 30 {
		t.Errorf("曲目数错误: %d", items[0].TrackCount)
	}
	if items[0].Creator != "网易云" {
		t.Errorf("创建者错误: %q", items[0].Creator)
	}
}

// 回归：上游模板把 URL 放在 onclick 的 JS 字符串上下文，html/template 会把
// & 转成 \u0026、/ 转成 \/。以前解析器不认这种形态，导致 ID/source 全空、
// creator 拼成一长串、卡片被误判成本地（App 显示「服务器库」、点开空白）。
// 这里是按 html/template 实际渲染结果写的，必须保持能通过。
const sampleJSContextHTML = `<div class="playlist-card" onclick="navigateTo('\/music\/album?creator=%E5%91%A8%E6%9D%B0%E4%BC%A6\u0026id=123\u0026name=%E6%B5%8B%E8%AF%95%E4%B8%93%E8%BE%91\u0026source=netease\u0026track_count=10')">
 <div class="playlist-cover"><img src="https://img.example.com/c.jpg"></div>
 <div class="playlist-meta">
  <div class="playlist-title">测试专辑</div>
  <div class="playlist-author"><i class="fa-regular fa-user"></i> 周杰伦</div>
 </div>
</div>`

func TestCollectionsJSContextEscaping(t *testing.T) {
	items, err := Collections(sampleJSContextHTML, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 {
		t.Fatalf("want 1, got %d", len(items))
	}
	it := items[0]
	if it.ID != "123" || it.Source != "netease" {
		t.Errorf("ID/source 解析错误: %+v", it)
	}
	if it.Creator != "周杰伦" {
		t.Errorf("作者被 query 污染: %q", it.Creator)
	}
	if it.TrackCount != 10 {
		t.Errorf("曲目数错误: %d", it.TrackCount)
	}
}

// 回归：本地歌单的链接不带 source 参数，必须标成 local，
// 否则 App 会显示「未知平台」。
func TestCollectionsLocalPlaylistWithoutSource(t *testing.T) {
	html := `<div class="playlist-card" onclick="navigateTo('\/music\/collection?id=42')">
 <div class="playlist-title">我的自建歌单</div>
</div>`
	items, err := Collections(html, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != "42" || items[0].Source != "local" {
		t.Fatalf("本地歌单解析错误: %+v", items)
	}
}

// 回归：onclick 里的 cover 是上游绝对地址，不能覆盖 img src 已经转好的
// 网关代理路径，否则客户端拿到绝对 URL 无法签名，专辑/歌单封面全空。
func TestCollectionsCoverUsesProxyPath(t *testing.T) {
	proxy := func(raw string) string { return "/api/cover?url=" + raw }
	items, err := Collections(samplePlaylists, proxy)
	if err != nil {
		t.Fatal(err)
	}
	want := proxy("https://img.example.com/c.jpg")
	if items[0].Cover != want {
		t.Errorf("封面应走代理路径，got %q want %q", items[0].Cover, want)
	}
}

// img 没给出封面时，才从 onclick 的 cover 参数兜底，且同样转代理路径。
func TestCollectionsCoverFallbackToOnclick(t *testing.T) {
	html := `<div class="playlist-card" onclick="navigateTo('/music/album?id=9&amp;source=netease&amp;cover=https%3A%2F%2Fimg.example.com%2Ffallback.jpg')">
 <div class="playlist-title">兜底封面</div>
</div>`
	proxy := func(raw string) string { return "/api/cover?url=" + raw }
	items, err := Collections(html, proxy)
	if err != nil {
		t.Fatal(err)
	}
	want := proxy("https://img.example.com/fallback.jpg")
	if items[0].Cover != want {
		t.Errorf("兜底封面应走代理路径，got %q want %q", items[0].Cover, want)
	}
}

const sampleToplists = `<section class="category-panel toplist-panel">
 <div class="category-source-tabs">
  <button class="category-source-tab" data-target="toplist-panel-netease">
   <span class="category-source-tab-name">网易云音乐</span><span class="category-source-tab-count">12</span>
  </button>
 </div>
 <div class="category-source-panels">
  <div class="category-source-panel is-active" id="toplist-panel-netease" role="tabpanel">
   <div class="toplist-grid">
    <a class="toplist-card" href="/music/toplist_songs?source=netease&amp;toplist_id=1&amp;toplist_name=%E7%83%AD%E6%AD%8C%E6%A6%9C&amp;update_frequency=%E6%AF%8F%E6%97%A5%E6%9B%B4%E6%96%B0">
     <div class="toplist-cover"><img src="https://img.example.com/t.jpg"></div>
     <div class="toplist-meta"><div class="toplist-title">热歌榜</div></div>
    </a>
   </div>
  </div>
 </div>
</section>`

func TestToplists(t *testing.T) {
	groups, err := Toplists(sampleToplists, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Source != "netease" || groups[0].Name != "网易云音乐" {
		t.Fatalf("分组解析错误: %+v", groups)
	}
	if len(groups[0].Items) != 1 {
		t.Fatalf("榜单条目数错误: %d", len(groups[0].Items))
	}
	item := groups[0].Items[0]
	if item.ID != "1" || item.Name != "热歌榜" || item.UpdateFrequency != "每日更新" {
		t.Errorf("榜单条目错误: %+v", item)
	}
}

// 分类歌单页（/music/category_playlists）的卡片是懒加载：src 是 1px 占位图，
// 真封面在 data-src。只认 src 会让整页卡片没有封面（用户在 2.0.24 上看到的）。
func TestCollectionsCoverFromLazyDataSrc(t *testing.T) {
	html := `<div class="playlist-card" onclick="navigateTo('/music/playlist?id=77&amp;source=netease')">
 <div class="playlist-cover"><img src="data:image/gif;base64,R0lGOD" data-src="https://img.example.com/lazy.jpg"></div>
</div>`
	proxy := func(raw string) string { return "/api/cover?url=" + raw }
	items, err := Collections(html, proxy)
	if err != nil || len(items) != 1 {
		t.Fatalf("解析失败：err=%v items=%d", err, len(items))
	}
	if want := "/api/cover?url=https://img.example.com/lazy.jpg"; items[0].Cover != want {
		t.Errorf("懒加载封面未取到，got %q want %q", items[0].Cover, want)
	}
}

// 模板没有 .playlist-cover 容器时，退到卡片里第一张图；也没有图就用
// background-image。两者都为空的卡片保持空封面，不抛错。
func TestCollectionsCoverFallsBackToAnyImgOrBackground(t *testing.T) {
	html := `<div class="playlist-card" onclick="navigateTo('/music/playlist?id=1&amp;source=netease')">
 <div class="playlist-title">无容器封面</div><img data-src="https://img.example.com/plain.jpg">
</div>
<div class="playlist-card" onclick="navigateTo('/music/playlist?id=2&amp;source=netease')">
 <div class="playlist-cover" style="background-image: url('https://img.example.com/bg.jpg')"></div>
</div>
<div class="playlist-card" onclick="navigateTo('/music/playlist?id=3&amp;source=netease')">
 <div class="playlist-title">完全没有图</div>
</div>`
	items, err := Collections(html, nil)
	if err != nil || len(items) != 3 {
		t.Fatalf("解析失败：err=%v items=%d", err, len(items))
	}
	if got := items[0].Cover; got != "https://img.example.com/plain.jpg" {
		t.Errorf("未退到卡片内任意 img，got %q", got)
	}
	if got := items[1].Cover; got != "https://img.example.com/bg.jpg" {
		t.Errorf("未解析 background-image，got %q", got)
	}
	if got := items[2].Cover; got != "" {
		t.Errorf("没图时应为空，got %q", got)
	}
}
