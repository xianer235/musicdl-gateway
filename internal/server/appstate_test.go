package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xianer235/musicdl-gateway/internal/httpx"
)

// newAppStateServer 装一个只管 app-state 的小 mux，鉴权直接用真 token。
func newAppStateServer(t *testing.T, dir string) http.Handler {
	t.Helper()
	h := &appStateHandler{dir: dir}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/app-state/{name}", h.get)
	mux.HandleFunc("PUT /api/app-state/{name}", h.put)
	return mux
}

func doJSON(t *testing.T, mux http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestAppStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	mux := newAppStateServer(t, dir)

	empty := doJSON(t, mux, http.MethodGet, "/api/app-state/playlists", "")
	if empty.Code != http.StatusOK {
		t.Fatalf("首次读取状态码 = %d，期望 200", empty.Code)
	}
	var first appStateRecord
	if err := json.Unmarshal(empty.Body.Bytes(), &first); err != nil {
		t.Fatalf("解析首次读取失败: %v", err)
	}
	if first.Rev != 0 || strings.TrimSpace(string(first.Data)) != "null" {
		t.Fatalf("首次读取应是空备份，实际 rev=%d data=%s", first.Rev, first.Data)
	}

	put := doJSON(t, mux, http.MethodPut, "/api/app-state/playlists",
		`{"baseRev":0,"data":{"modifiedAt":"2026-12-09T00:00:00Z","playlists":[{"id":"a"}]}}`)
	if put.Code != http.StatusOK {
		t.Fatalf("首次写入状态码 = %d，期望 200，响应 %s", put.Code, put.Body.String())
	}
	var saved appStateRecord
	if err := json.Unmarshal(put.Body.Bytes(), &saved); err != nil {
		t.Fatalf("解析写入结果失败: %v", err)
	}
	if saved.Rev != 1 {
		t.Fatalf("首次写入后 rev = %d，期望 1", saved.Rev)
	}
	if saved.UpdatedAt == nil {
		t.Fatal("写入后 updatedAt 不能为空")
	}

	read := doJSON(t, mux, http.MethodGet, "/api/app-state/playlists", "")
	var got appStateRecord
	if err := json.Unmarshal(read.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析读取结果失败: %v", err)
	}
	if got.Rev != 1 || !strings.Contains(string(got.Data), `"id":"a"`) {
		t.Fatalf("读回来的内容不对：rev=%d data=%s", got.Rev, got.Data)
	}
}

func TestAppStateConflictReturnsCurrent(t *testing.T) {
	mux := newAppStateServer(t, t.TempDir())

	if rec := doJSON(t, mux, http.MethodPut, "/api/app-state/playlists",
		`{"baseRev":0,"data":{"v":1}}`); rec.Code != http.StatusOK {
		t.Fatalf("准备数据失败: %d", rec.Code)
	}

	// 另一台设备还拿着 rev=0 写，必须被拒绝，并把服务器当前那份带回去。
	conflict := doJSON(t, mux, http.MethodPut, "/api/app-state/playlists",
		`{"baseRev":0,"data":{"v":2}}`)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("冲突写入状态码 = %d，期望 409", conflict.Code)
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		Current appStateRecord `json:"current"`
	}
	if err := json.Unmarshal(conflict.Body.Bytes(), &payload); err != nil {
		t.Fatalf("解析冲突响应失败: %v", err)
	}
	if payload.Error.Code != "conflict" {
		t.Fatalf("冲突错误码 = %q，期望 conflict", payload.Error.Code)
	}
	if payload.Current.Rev != 1 || !strings.Contains(string(payload.Current.Data), `"v":1`) {
		t.Fatalf("冲突响应没带回服务器当前内容：rev=%d data=%s", payload.Current.Rev, payload.Current.Data)
	}
}

func TestAppStateSameContentDoesNotBumpRev(t *testing.T) {
	mux := newAppStateServer(t, t.TempDir())
	body := `{"baseRev":0,"data":{"v":1}}`
	if rec := doJSON(t, mux, http.MethodPut, "/api/app-state/playlists", body); rec.Code != http.StatusOK {
		t.Fatalf("首次写入失败: %d", rec.Code)
	}
	// 防抖上传会重复提交同一份内容，不能每次都算一次修改。
	repeat := doJSON(t, mux, http.MethodPut, "/api/app-state/playlists",
		`{"baseRev":1,"data":{"v":1}}`)
	var saved appStateRecord
	if err := json.Unmarshal(repeat.Body.Bytes(), &saved); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if saved.Rev != 1 {
		t.Fatalf("内容相同 rev 不该涨，实际 %d", saved.Rev)
	}
}

func TestAppStateRejectsBadNameAndEmptyData(t *testing.T) {
	mux := newAppStateServer(t, t.TempDir())

	if rec := doJSON(t, mux, http.MethodGet, "/api/app-state/BadName", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("非法名字状态码 = %d，期望 400", rec.Code)
	}
	if rec := doJSON(t, mux, http.MethodPut, "/api/app-state/playlists", `{"baseRev":0}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("空 data 状态码 = %d，期望 400", rec.Code)
	}
}

func TestAppStateWithoutDataDirIs503(t *testing.T) {
	mux := newAppStateServer(t, "")
	rec := doJSON(t, mux, http.MethodGet, "/api/app-state/playlists", "")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("没配数据目录时状态码 = %d，期望 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "storage_unavailable") {
		t.Fatalf("503 要带 storage_unavailable 错误码，实际 %s", rec.Body.String())
	}
}

// healthz 的 storage 段要能区分三种情况：没配、配了能写、配了写不进。
// 用户按 App 的提示去 NAS 上改 compose，靠的就是这个字段。
func TestAppStateStatusReportsStorage(t *testing.T) {
	t.Run("没配数据目录", func(t *testing.T) {
		h := &appStateHandler{}
		got := h.status()
		if got.Configured || got.Writable {
			t.Fatalf("未配置时不该报可用：%+v", got)
		}
		if got.Problem == "" {
			t.Fatal("未配置时要给出原因")
		}
	})

	t.Run("配了且能写", func(t *testing.T) {
		dir := t.TempDir()
		h := &appStateHandler{dir: dir}
		got := h.status()
		if !got.Configured || !got.Writable {
			t.Fatalf("临时目录应可写：%+v", got)
		}
		if got.Path == "" || got.Problem != "" {
			t.Fatalf("可写时要有路径、没有问题描述：%+v", got)
		}
		// 探针文件不能留在目录里。
		entries, err := os.ReadDir(filepath.Join(dir, appStateDirName))
		if err != nil {
			t.Fatalf("读目录失败: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("探测后不应留下文件，实际 %d 个", len(entries))
		}
	})

	t.Run("配了但建不出目录", func(t *testing.T) {
		// 拿一个普通文件当数据目录：MkdirAll 必然失败，且不依赖跑测试的用户身份
		// （chmod 0555 对 root 无效，CI 与本机结论会不一致）。
		file := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatalf("准备文件失败: %v", err)
		}
		h := &appStateHandler{dir: file}
		got := h.status()
		if !got.Configured || got.Writable {
			t.Fatalf("建不出目录时不该报可写：%+v", got)
		}
		if got.Problem == "" {
			t.Fatal("要给出原因")
		}
	})

	t.Run("结果会缓存", func(t *testing.T) {
		h := &appStateHandler{dir: t.TempDir()}
		first := h.status()
		// 缓存期内把目录删掉也不会重算：避免每次 /healthz 都写盘。
		if err := os.RemoveAll(h.dir); err != nil {
			t.Fatalf("删目录失败: %v", err)
		}
		if second := h.status(); second != first {
			t.Fatalf("30 秒内应返回缓存，first=%+v second=%+v", first, second)
		}
	})
}

// 没配目录时的提示必须写明「怎么改」，不能只说「没开启」。
func TestAppStateErrorHintsAreActionable(t *testing.T) {
	h := &appStateHandler{}
	_, err := h.root()
	if err == nil {
		t.Fatal("未配置时应返回错误")
	}
	apiErr, ok := httpx.As(err)
	if !ok {
		t.Fatalf("错误类型不对: %T", err)
	}
	if apiErr.Code != httpx.CodeStorageUnavailable {
		t.Fatalf("错误码 = %s，期望 %s", apiErr.Code, httpx.CodeStorageUnavailable)
	}
	if !strings.Contains(apiErr.Hint, "GATEWAY_DATA_DIR") {
		t.Fatalf("提示里要写清环境变量名，实际 %q", apiErr.Hint)
	}
}
