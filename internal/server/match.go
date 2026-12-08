package server

import (
	"context"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/xianer235/musicdl-gateway/internal/parse"
)

const (
	// matchFoundTTL 是「匹配到了」的缓存时长。封面和歌词基本不变，
	// 但换一个更合适的音源版本可能带来更好的图，给 7 天足够。
	matchFoundTTL = 7 * 24 * time.Hour
	// matchMissTTL 是「没匹配到」的缓存时长。要短：上游偶发超时不该让
	// 这首歌一整天都补不上封面；但也不能不缓存，否则每次翻列表都在搜。
	matchMissTTL = 10 * time.Minute
	// matchCacheLimit 是缓存条数上限。整库 1113 首，留一倍余量。
	matchCacheLimit = 2500
	// matchTimeout 是一次在线匹配（含搜索 + 解析）的时间预算。
	// 封面请求本质是图片加载，6 秒还没结果不如直接给占位图。
	matchTimeout = 6 * time.Second
	// matchPageSize 只取搜索首页的前几条。匹配靠歌名+歌手，不靠翻页。
	matchPageSize = 10
)

// match 是一条在线匹配结果：封面地址 + 可用于取歌词的在线曲目坐标。
type match struct {
	Cover  string
	Source string
	ID     string
}

type matchEntry struct {
	result  *match // nil 表示负缓存（确实没匹配到）
	expires time.Time
}

// matcher 在本地曲目缺封面/歌词时，按「歌名 + 歌手」去上游在线库找最像的一首。
//
// 只在播放链路触发（/api/cover?id= 与 /api/lyric/local/{id}），不做批量预匹配：
// 1113 首逐首搜既慢，匹配错了还会把整库封面都污染成错的图。
// 播到哪首匹配哪首，成本低且错了只影响那一首。
type matcher struct {
	client htmlClient
	lib    *Library

	mu    sync.Mutex
	cache map[string]matchEntry
}

func newMatcher(client htmlClient, lib *Library) *matcher {
	return &matcher{
		client: client,
		lib:    lib,
		cache:  make(map[string]matchEntry),
	}
}

// find 返回 nil 表示没匹配到（或上游失败），调用方保持原有的降级行为。
func (m *matcher) find(ctx context.Context, title, artist string) *match {
	if m == nil {
		return nil
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return nil
	}

	key := normalizeMusicName(title) + "|" + normalizeMusicName(artist)
	if res, ok := m.cached(key); ok {
		return res
	}

	ctx, cancel := context.WithTimeout(ctx, matchTimeout)
	defer cancel()

	values := url.Values{}
	values.Set("q", strings.TrimSpace(title+" "+artist))
	values.Set("type", "song")
	values.Set("page_size", strconv.Itoa(matchPageSize))

	html, err := fetchHTMLPage(ctx, m.client, "/music/search", values)
	if err != nil {
		slog.Warn("在线匹配：搜索失败", "title", title, "artist", artist, "err", err)
		m.store(key, nil, matchMissTTL)
		return nil
	}

	// 用宽松版解析：搜索无结果时页面可能没有 result-list，
	// 严格版会把它当成「上游改版」，而这里空列表就是正常结论。
	songs, err := parse.Songs(html, nil)
	if err != nil {
		slog.Warn("在线匹配：解析失败", "title", title, "artist", artist, "err", err)
		m.store(key, nil, matchMissTTL)
		return nil
	}

	song := pickBestMatch(songs, title, artist)
	if song == nil {
		slog.Info("在线匹配：没有足够像的结果",
			"title", title, "artist", artist, "candidates", len(songs))
		m.store(key, nil, matchMissTTL)
		return nil
	}

	res := &match{Cover: song.Cover, Source: song.Source, ID: song.ID}
	slog.Info("在线匹配：命中",
		"title", title, "artist", artist,
		"matchedTitle", song.Title, "matchedArtist", song.Artist,
		"source", song.Source, "hasCover", song.Cover != "")
	m.store(key, res, matchFoundTTL)
	return res
}

func (m *matcher) cached(key string) (*match, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.cache[key]
	if !ok || time.Now().After(entry.expires) {
		return nil, false
	}
	return entry.result, true
}

func (m *matcher) store(key string, res *match, ttl time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.cache) >= matchCacheLimit {
		now := time.Now()
		for k, entry := range m.cache {
			if now.After(entry.expires) {
				delete(m.cache, k)
			}
		}
		// 清完过期项还满，就整体重置：整库有上限，重匹配一轮远比内存无限增长划算。
		if len(m.cache) >= matchCacheLimit {
			m.cache = make(map[string]matchEntry)
		}
	}
	m.cache[key] = matchEntry{result: res, expires: time.Now().Add(ttl)}
}

// pickBestMatch 在搜索结果里挑一首「歌名对得上、歌手也沾边」的。
//
// 宁可不给，也不给错的：一张错封面比没有封面更让人困惑。
// 优先顺序：原始歌名完全一致 → 规范化后一致（Live/伴奏括号被抹平）
// → 包含关系。这样同一首歌有原版和 Live 两个结果时，取原版那张图。
func pickBestMatch(songs []parse.Song, title, artist string) *parse.Song {
	wantTitle := normalizeMusicName(title)
	if wantTitle == "" {
		return nil
	}
	wantArtists := splitArtists(artist)
	wantRaw := strings.TrimSpace(title)

	var sameNormalized, loose *parse.Song
	for i := range songs {
		s := &songs[i]
		if s.Cover == "" {
			continue
		}
		gotTitle := normalizeMusicName(s.Title)
		if gotTitle == "" {
			continue
		}
		if gotTitle != wantTitle &&
			!strings.Contains(gotTitle, wantTitle) &&
			!strings.Contains(wantTitle, gotTitle) {
			continue
		}
		// 本地文件常常没写歌手：这时只看歌名，多一分命中机会。
		if len(wantArtists) > 0 && !artistsOverlap(s.Artist, wantArtists) {
			continue
		}
		if strings.TrimSpace(s.Title) == wantRaw {
			return s
		}
		if gotTitle == wantTitle {
			if sameNormalized == nil {
				sameNormalized = s
			}
			continue
		}
		if loose == nil {
			loose = s
		}
	}
	if sameNormalized != nil {
		return sameNormalized
	}
	return loose
}

// normalizeMusicName 抹平那些「同一首歌写法不同」的差异：
// 大小写、空格、括号里的版本标注（(Live)、(伴奏)、[HQ]）、常见连接符。
func normalizeMusicName(raw string) string {
	var b strings.Builder
	depth := 0
	for _, r := range strings.ToLower(raw) {
		switch r {
		case '(', '（', '[', '【', '{':
			depth++
			continue
		case ')', '）', ']', '】', '}':
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth > 0 {
			continue
		}
		if unicode.IsSpace(r) || strings.ContainsRune("-_.·・'\"", r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// splitArtists 把「A/B、C」拆成单个歌手名，逐个规范化。
func splitArtists(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case '/', '、', ',', '，', '&', ';', '；':
			return true
		}
		return false
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if n := normalizeMusicName(f); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// artistsOverlap 判断候选结果的歌手与本地记录是否有交集。
// 合作曲目的写法经常一边多一个 feat.，所以允许互相包含。
func artistsOverlap(raw string, want []string) bool {
	for _, got := range splitArtists(raw) {
		for _, w := range want {
			if got == w || strings.Contains(got, w) || strings.Contains(w, got) {
				return true
			}
		}
	}
	return false
}
