module github.com/xianer235/musicdl-gateway

// 最低版本要求 1.22：路由使用 net/http ServeMux 的方法+通配符语法。
// 只依赖标准库，不引入 Web 框架（阶段三解析 HTML 时再引入 goquery）。
go 1.23.0

require (
	github.com/PuerkitoBio/goquery v1.10.3 // indirect
	github.com/andybalholm/cascadia v1.3.3 // indirect
	golang.org/x/net v0.39.0 // indirect
)
