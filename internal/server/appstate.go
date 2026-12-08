package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// app-state：给 App 存自己产生的数据（目前只有歌单）。
//
// 为什么不放进 music-dl：那边的「自建歌单」只能装它库里的歌，手机本地音乐和
// 离线副本都装不进去，断网还看不到。歌单的**真相**一直在 App 本地，这里只是
// 一份备份——手机丢了、换了、重装了，能把它捞回来。
//
// 约定：
//   - 一个名字一份文件，`<dir>/app-state/<name>.json`；
//   - 写入走「临时文件 + rename」，正在被读的请求不会读到半份 JSON；
//   - 每次成功写入 rev + 1。PUT 必须带上读到的 rev（baseRev），对不上返回
//     409 并附上服务器当前那份，客户端合并后再写，避免两台设备互相覆盖；
//   - 内容完全相同时不涨 rev，防抖上传重复提交不会变成「每 3 秒一个新版本」。
const (
	appStateMaxBytes = 2 << 20 // 2MB：歌单纯引用，几百首也就几十 KB
	appStateDirName  = "app-state"
)

var appStateNameExp = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

type appStateRecord struct {
	Name      string          `json:"name"`
	Rev       int             `json:"rev"`
	UpdatedAt *time.Time      `json:"updatedAt"`
	Data      json.RawMessage `json:"data"`
}

type appStateHandler struct {
	dir string
	mu  sync.Mutex
}

func (h *appStateHandler) root() (string, error) {
	if h.dir == "" {
		return "", httpx.ErrStateStorage.Wrap(errors.New("GATEWAY_DATA_DIR 未配置"))
	}
	root := filepath.Join(h.dir, appStateDirName)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", httpx.ErrStateStorage.Wrap(err)
	}
	return root, nil
}

func (h *appStateHandler) path(name string) string {
	return filepath.Join(h.dir, appStateDirName, name+".json")
}

// read 读不到文件就当成「还没有备份」，不是错误：新装、新部署、第一次备份
// 都会走到这里，客户端拿 rev=0 直接写即可。
func (h *appStateHandler) read(name string) (appStateRecord, error) {
	empty := appStateRecord{Name: name}
	raw, err := os.ReadFile(h.path(name))
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	var record appStateRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		// 文件被外部改坏：当成空备份，让客户端重新覆盖，而不是永远 500。
		return empty, nil
	}
	record.Name = name
	return record, nil
}

func (h *appStateHandler) get(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appStateNameExp.MatchString(name) {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest)
		return
	}
	if _, err := h.root(); err != nil {
		httpx.WriteError(w, r, err)
		return
	}
	h.mu.Lock()
	record, err := h.read(name)
	h.mu.Unlock()
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrStateStorage.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, record)
}

func (h *appStateHandler) put(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !appStateNameExp.MatchString(name) {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest)
		return
	}
	if _, err := h.root(); err != nil {
		httpx.WriteError(w, r, err)
		return
	}

	body := http.MaxBytesReader(w, r.Body, appStateMaxBytes)
	var request struct {
		BaseRev int             `json:"baseRev"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(body).Decode(&request); err != nil {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(err))
		return
	}
	if len(request.Data) == 0 || bytes.Equal(bytes.TrimSpace(request.Data), []byte("null")) {
		httpx.WriteError(w, r, httpx.ErrInvalidRequest.Wrap(errors.New("data 为空")))
		return
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	current, err := h.read(name)
	if err != nil {
		httpx.WriteError(w, r, httpx.ErrStateStorage.Wrap(err))
		return
	}
	if request.BaseRev != current.Rev {
		// 带上服务器当前那份，客户端合并后带新 rev 重试，不用再发一次 GET。
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{
			"error": map[string]any{
				"code":    httpx.CodeConflict,
				"message": "备份已被其它设备更新",
			},
			"current": current,
		})
		return
	}
	if current.Data != nil && bytes.Equal(compactJSON(current.Data), compactJSON(request.Data)) {
		httpx.WriteJSON(w, http.StatusOK, current)
		return
	}

	now := time.Now().UTC()
	next := appStateRecord{
		Name:      name,
		Rev:       current.Rev + 1,
		UpdatedAt: &now,
		Data:      request.Data,
	}
	if err := h.write(next); err != nil {
		httpx.WriteError(w, r, httpx.ErrStateStorage.Wrap(err))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, next)
}

// write 先写临时文件再 rename：读请求任何时刻拿到的都是完整的旧版或新版，
// 不会拿到写了一半的 JSON。
func (h *appStateHandler) write(record appStateRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	target := h.path(record.Name)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// compactJSON 压掉空白后再比较，纯格式差异不算改过内容。
func compactJSON(raw json.RawMessage) []byte {
	buf := &bytes.Buffer{}
	if err := json.Compact(buf, raw); err != nil {
		return raw
	}
	return buf.Bytes()
}
