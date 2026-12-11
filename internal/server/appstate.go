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

	// status 自检结果缓存：/healthz 会被 App 的「测试连接」频繁调用，
	// 每次都在数据卷上写一个探针文件没必要。
	statusAt    time.Time
	statusValue appStateStatus
}

// appStateStatus 是 /healthz 里的 storage 段：备份目录到底能不能用。
//
// 为什么要暴露它：备份失败时 App 只能看到「服务器没有开启数据目录」，
// 用户跑去 NAS 上翻目录，却分不清是「没配环境变量」还是「卷挂了但写不进」
// （bind mount 的属主是 root 时，容器里的 uid 10001 就会写失败）。
// 这里把两种情况分开报，App 才能直接说下一步改哪。
type appStateStatus struct {
	// Configured 表示设了 GATEWAY_DATA_DIR。
	Configured bool `json:"configured"`
	// Writable 表示真的能建目录、能写文件（写过探针并删掉）。
	Writable bool `json:"writable"`
	// Path 是备份文件所在目录，方便用户直接去看。
	Path string `json:"path,omitempty"`
	// Problem 是给人看的一句话，可写时为空。
	Problem string `json:"problem,omitempty"`
}

// appStateProbeTTL 是自检结果的有效期。用户改完 compose 重启容器就会重算，
// 留着 30 秒只是为了让连点几次「测试连接」不重复写盘。
const appStateProbeTTL = 30 * time.Second

// status 返回备份目录状态，必要时写一个探针文件验证可写性。
func (h *appStateHandler) status() appStateStatus {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !h.statusAt.IsZero() && time.Since(h.statusAt) < appStateProbeTTL {
		return h.statusValue
	}

	value := appStateStatus{}
	if h.dir == "" {
		value.Problem = "没有设置 GATEWAY_DATA_DIR，备份没地方存"
	} else {
		value.Configured = true
		value.Path = filepath.Join(h.dir, appStateDirName)
		root, err := h.root()
		switch {
		case err != nil:
			value.Problem = "建不出备份目录，多半是 /data 的权限"
		default:
			probe := filepath.Join(root, ".probe")
			if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
				value.Problem = "备份目录写不进去，多半是 /data 的权限"
			} else {
				_ = os.Remove(probe)
				value.Writable = true
			}
		}
	}

	h.statusAt = time.Now()
	h.statusValue = value
	return value
}

// stateStorageError 复制一份 ErrStateStorage 并换上更具体的说明。
//
// 预定义错误是包级单例，不能直接改字段（并发共享会串台）。
func stateStorageError(message, hint string) *httpx.Error {
	clone := *httpx.ErrStateStorage
	clone.Message = message
	clone.Hint = hint
	return &clone
}

func (h *appStateHandler) root() (string, error) {
	if h.dir == "" {
		return "", stateStorageError(
			"服务器没有开启数据目录，暂时存不了备份",
			"给网关容器挂一个卷，并设置 GATEWAY_DATA_DIR=/data，然后重启容器",
		).Wrap(errors.New("GATEWAY_DATA_DIR 未配置"))
	}
	root := filepath.Join(h.dir, appStateDirName)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", stateStorageError(
			"服务器建不出备份目录",
			"检查 /data 的权限：容器内以 uid 10001 写入。bind mount 要先 chown 10001:10001，或改用命名卷 gateway-state",
		).Wrap(err)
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
		httpx.WriteError(w, r, stateStorageError(
			"备份读写出错，暂时存不了",
			"检查 /data 的权限：容器内以 uid 10001 写入，bind mount 要先 chown 10001:10001，或改用命名卷 gateway-state",
		).Wrap(err))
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
		httpx.WriteError(w, r, stateStorageError(
			"备份读写出错，暂时存不了",
			"检查 /data 的权限：容器内以 uid 10001 写入，bind mount 要先 chown 10001:10001，或改用命名卷 gateway-state",
		).Wrap(err))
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
		httpx.WriteError(w, r, stateStorageError(
			"备份读写出错，暂时存不了",
			"检查 /data 的权限：容器内以 uid 10001 写入，bind mount 要先 chown 10001:10001，或改用命名卷 gateway-state",
		).Wrap(err))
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
