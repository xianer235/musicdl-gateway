package parse

import (
	"testing"
)

const sampleSongs = `<ul class="result-list">
<li class="song-card" data-id="abc123" data-source="netease" data-album-id="99"
 data-album="测试专辑" data-duration="245" data-name="稻香" data-artist="周杰伦"
 data-cover="https://p1.example.com/cover.jpg"
 data-extra='{"bitrate":320,"size":"9876543","preview_only":false}'>
 <a href="https://music.example.com/song/abc123" class="song-title-link">稻香</a>
</li>
<li class="song-card" data-id="local-1" data-source="local" data-album=""
 data-duration="0" data-name="晚安" data-artist="未知歌手" data-cover=""
 data-extra='{"ext":"mp3","file_id":"xyz"}'></li>
</ul>`

func TestSongs(t *testing.T) {
	songs, err := Songs(sampleSongs, func(u string) string { return "/api/cover?url=proxied" })
	if err != nil {
		t.Fatal(err)
	}
	if len(songs) != 2 {
		t.Fatalf("want 2 songs, got %d", len(songs))
	}
	s := songs[0]
	if s.ID != "abc123" || s.Source != "netease" || s.Title != "稻香" || s.Artist != "周杰伦" {
		t.Errorf("字段解析错误: %+v", s)
	}
	if s.Duration != 245 || s.Album != "测试专辑" {
		t.Errorf("专辑/时长错误: %+v", s)
	}
	if s.Cover != "/api/cover?url=proxied" {
		t.Errorf("封面未走代理回调: %q", s.Cover)
	}
	if s.Bitrate != "320" {
		t.Errorf("码率提取错误: %q", s.Bitrate)
	}
	if s.URL == "" {
		t.Error("原始链接没解析出来")
	}
	if songs[1].Cover != "" || songs[1].Bitrate != "" {
		t.Errorf("空字段应为空: %+v", songs[1])
	}
}

func TestSongsStrict_NoStructure(t *testing.T) {
	// 登录页/错误页：没有 result-list，必须报错而不是返回空数组。
	_, err := SongsStrict(`<html><body><h1>未登录</h1></body></html>`, nil)
	if err == nil {
		t.Fatal("结构缺失时应返回错误")
	}
}

func TestSongsStrict_EmptyResult(t *testing.T) {
	// 真的搜不到：有结果容器但是空的，返回空数组是合法的。
	songs, err := SongsStrict(`<ul class="result-list"></ul>`, nil)
	if err != nil {
		t.Fatalf("空结果不应报错: %v", err)
	}
	if len(songs) != 0 {
		t.Errorf("want 0, got %d", len(songs))
	}
}
