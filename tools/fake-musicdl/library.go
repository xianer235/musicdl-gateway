package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// fakeTrack 模仿真实 /music/local_music 的字段（真实站点返回 15 个字段，
// 这里只保留网关会读到的那些，含 name/cover/extra 这几个易错点）。
type fakeTrack struct {
	ID       string         `json:"id"`
	Source   string         `json:"source"`
	Name     string         `json:"name"`
	Artist   string         `json:"artist"`
	Album    string         `json:"album"`
	Cover    string         `json:"cover"`
	Duration int            `json:"duration"`
	Filename string         `json:"filename"`
	Ext      string         `json:"ext"`
	Size     int64          `json:"size"`
	Extra    map[string]any `json:"extra"`
}

// 假曲库：刻意包含中文名、空封面的条目，以及带 extra 的条目。
func fakeLibrary() []fakeTrack {
	base := []struct {
		name, artist, album string
		cover               string
	}{
		{"晚安", "张三", "夜行", "https://p1.music.126.net/fake-cover-1.jpg"},
		{"第一首歌", "李四", "开始", ""},
		{"Long Drive", "Wang Wu", "Highway", "https://p1.music.126.net/fake-cover-2.jpg"},
		{"雨天的下午", "赵六", "阴天", ""},
		{"测试曲目 5", "张三", "夜行", ""},
		{"Silence", "Unknown", "", ""},
		{"星空", "李四", "开始", ""},
		{"回声", "赵六", "阴天", ""},
		{"纯音乐 9", "Various", "合辑", ""},
		{"最后一首", "Wang Wu", "Highway", ""},
	}

	out := make([]fakeTrack, 0, len(base))
	for i, b := range base {
		t := fakeTrack{
			ID:       fmt.Sprintf("fakeid%03d", i+1),
			Source:   "local",
			Name:     b.name,
			Artist:   b.artist,
			Album:    b.album,
			Cover:    b.cover,
			Duration: 5,
			Filename: fmt.Sprintf("%s.flac", b.name),
			Ext:      "flac",
			Size:     int64(len(fakeWAV())),
		}
		// 真实站点里 extra 是音频元信息（码率、采样率等），部分源播放依赖它。
		if i%2 == 0 {
			t.Extra = map[string]any{"bitrate": "320k", "sample_rate": "44100"}
		}
		out = append(out, t)
	}
	return out
}

// handleLocalMusic 复刻 GET /music/local_music 的分页契约。
func (s *server) handleLocalMusic(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		http.Redirect(w, r, "/music/login", http.StatusFound)
		return
	}

	all := fakeLibrary()
	offset := atoiDefault(r.URL.Query().Get("offset"), 0)
	limit := atoiDefault(r.URL.Query().Get("limit"), 50)
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = 50
	}
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + limit
	if end > len(all) {
		end = len(all)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"total":    len(all),
		"tracks":   all[offset:end],
		"offset":   offset,
		"limit":    limit,
		"has_more": end < len(all),
	})
}

// handleDownload 复刻 GET /music/download，返回一段可播放的 WAV 并支持 Range。
//
// 用真音频而不是随机字节：这样浏览器能真的放出声，本地就能验证
// 「取播放地址 → 取流 → 拖动进度条」整条链路，不必碰 NAS。
func (s *server) handleDownload(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		http.Redirect(w, r, "/music/login", http.StatusFound)
		return
	}
	data := fakeWAV()

	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Accept-Ranges", "bytes")

	rangeHeader := r.Header.Get("Range")
	if rangeHeader == "" {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	start, end, ok := parseRange(rangeHeader, int64(len(data)))
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	chunk := data[start : end+1]
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
	w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write(chunk)
}

// parseRange 解析单区间 Range（"bytes=0-1023" / "bytes=1024-"）。
// 多区间不在支持范围内，与真实上游行为一致。
func parseRange(spec string, size int64) (int64, int64, bool) {
	const prefix = "bytes="
	if !strings.HasPrefix(spec, prefix) {
		return 0, 0, false
	}
	spec = strings.TrimPrefix(spec, prefix)
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}

	var start, end int64
	var err error
	if parts[0] == "" {
		// 后缀区间：bytes=-1024 表示最后 1024 字节
		var n int64
		if n, err = strconv.ParseInt(parts[1], 10, 64); err != nil || n <= 0 {
			return 0, 0, false
		}
		start = size - n
		if start < 0 {
			start = 0
		}
		end = size - 1
	} else {
		if start, err = strconv.ParseInt(parts[0], 10, 64); err != nil {
			return 0, 0, false
		}
		if parts[1] == "" {
			end = size - 1
		} else if end, err = strconv.ParseInt(parts[1], 10, 64); err != nil {
			return 0, 0, false
		}
	}
	if start < 0 || start >= size || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

// fakeWAV 生成 5 秒方波（8kHz / 16bit / 单声道 ≈ 80KB）。
// 首次调用后缓存，避免每次请求都重算 4 万个采样。
// 并发下最多重复生成几次，内容相同，无害。
var wavCache []byte

func fakeWAV() []byte {
	if wavCache != nil {
		return wavCache
	}
	const (
		rate     = 8000
		seconds  = 5
		channels = 1
		bits     = 16
	)
	samples := rate * seconds
	pcm := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		// 用简单的方波式衰减，听感上比纯正弦更容易确认"确实有声音"。
		// 振幅从上到下缓慢衰减，5 秒内不会爆音。
		amp := 8000.0
		var v int16
		if (i*440/rate)%2 == 0 {
			v = int16(amp)
		} else {
			v = int16(-amp)
		}
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}

	buf := new(bytes.Buffer)
	byteRate := rate * channels * bits / 8
	blockAlign := channels * bits / 8

	buf.WriteString("RIFF")
	binary.Write(buf, binary.LittleEndian, uint32(36+len(pcm)))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	binary.Write(buf, binary.LittleEndian, uint32(16)) // fmt 块长度
	binary.Write(buf, binary.LittleEndian, uint16(1))  // PCM
	binary.Write(buf, binary.LittleEndian, uint16(channels))
	binary.Write(buf, binary.LittleEndian, uint32(rate))
	binary.Write(buf, binary.LittleEndian, uint32(byteRate))
	binary.Write(buf, binary.LittleEndian, uint16(blockAlign))
	binary.Write(buf, binary.LittleEndian, uint16(bits))
	buf.WriteString("data")
	binary.Write(buf, binary.LittleEndian, uint32(len(pcm)))
	buf.Write(pcm)

	wavCache = buf.Bytes()
	return wavCache
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
