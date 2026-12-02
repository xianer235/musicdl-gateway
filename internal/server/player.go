package server

import (
	_ "embed"
	"net/http"
)

//go:embed player.html
var playerHTML []byte

// playerHandler 提供内置自检页：GET /player
//
// 为什么把页面放进网关，而不是让用户自己找工具测：
//   - 同源，没有 CORS 问题（否则一个本地 HTML 文件调远程接口会被浏览器拦）；
//   - 手机浏览器直接打开就能听歌，App 完成前它就是可用的临时播放器；
//   - 页面上把「网关通 / 上游通 / 登录态」三件事摆在一起，
//     出问题时不用猜是哪一环坏了。
//
// 页面本身不含任何密钥，令牌由使用者在页面里填、存在其浏览器 localStorage。
// 因此这个端点不鉴权：拿到 HTML 也拿不到数据，真正的数据接口仍要 Bearer。
func playerHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// 页面随镜像更新，别让浏览器拿旧缓存导致前后端字段对不上。
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(playerHTML)
	})
}
