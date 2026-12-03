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
