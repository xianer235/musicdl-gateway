// Command fake-musicdl 是本地联调用的 music-dl 替身，只在开发时使用。
//
// 作用：没有 NAS / 没有真实 music-dl 时，用它验证网关的登录态维护（C1）。
// 它复刻真实站点的两个关键行为：
//   - 登录成功与失败都返回 302，区别只在 Location 指向哪个页面；
//   - 未登录访问业务接口时跳转到 /music/login，而不是返回 401。
//
// 用法：
//
//	go run ./tools/fake-musicdl -addr 127.0.0.1:18080 -user admin -pass admin
//
// 额外端点（真实站点没有，仅用于验收）：
//
//	GET /__expire  清空服务端会话，模拟"上游重启后登录态失效"
//	GET /__state   查看当前有效会话数量
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync"
)

type server struct {
	mu       sync.Mutex
	sessions map[string]struct{}
	user     string
	pass     string
	seq      int
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18080", "监听地址")
	user := flag.String("user", "admin", "管理员用户名")
	pass := flag.String("pass", "admin", "管理员密码")
	flag.Parse()

	s := &server{
		sessions: map[string]struct{}{},
		user:     *user,
		pass:     *pass,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/music/login", s.handleLogin)
	mux.HandleFunc("/music", s.handleIndex)
	mux.HandleFunc("/music/api/downloads/queue", s.handleQueue)
	mux.HandleFunc("/music/local_music", s.handleLocalMusic)
	mux.HandleFunc("/music/download", s.handleDownload)
	mux.HandleFunc("/__expire", s.handleExpire)
	mux.HandleFunc("/__state", s.handleState)

	log.Printf("fake music-dl 监听 %s（账号 %s / %s）", *addr, *user, *pass)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatal(err)
	}
}

func (s *server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "只支持 POST", http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}

	if r.PostFormValue("username") != s.user || r.PostFormValue("password") != s.pass {
		log.Printf("登录失败：账号或密码不对")
		http.Redirect(w, r, "/music/login", http.StatusFound)
		return
	}

	s.mu.Lock()
	s.seq++
	token := fmt.Sprintf("sess-%d", s.seq)
	s.sessions[token] = struct{}{}
	s.mu.Unlock()

	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    token,
		Path:     "/music",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	log.Printf("登录成功：%s", token)
	http.Redirect(w, r, "/music", http.StatusFound)
}

func (s *server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		http.Redirect(w, r, "/music/login", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte("<html><body>fake music-dl 首页</body></html>"))
}

func (s *server) handleQueue(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		// 真实站点对未登录的写操作就是跳登录页
		http.Redirect(w, r, "/music/login", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tasks":  []any{},
		"counts": map[string]int{"waiting": 0, "downloading": 0, "success": 0},
	})
}

func (s *server) handleExpire(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.sessions = map[string]struct{}{}
	s.mu.Unlock()
	log.Printf("已清空全部会话，下次访问将要求重新登录")
	_, _ = w.Write([]byte("sessions cleared\n"))
}

func (s *server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	n := len(s.sessions)
	s.mu.Unlock()
	_, _ = fmt.Fprintf(w, "valid sessions: %d\n", n)
}

func (s *server) authenticated(r *http.Request) bool {
	c, err := r.Cookie("session")
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sessions[c.Value]
	return ok
}
