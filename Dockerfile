# 多阶段构建：编译阶段用完即弃，运行镜像只留二进制。
# CGO 关掉才能得到静态链接的可执行文件，才可能跑在 alpine/scratch 上。
FROM golang:1.24-alpine AS build

WORKDIR /src

# 先只拷 go.mod：依赖不变时这一层能命中缓存，改代码不必重新下载依赖。
COPY go.mod ./
RUN go mod download

COPY . .

ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build \
        -trimpath \
        -ldflags "-s -w -X main.version=${VERSION}" \
        -o /out/gateway ./cmd/gateway

# 运行阶段用 alpine 而不是 scratch：
# 需要 CA 证书（上游若走 https）和 busybox sh 供 HEALTHCHECK 使用。
# 时区数据不装 tzdata 包，改由程序内置（见 cmd/gateway/main.go 的 time/tzdata）。
FROM alpine:3.20

# /data 是 App 备份（歌单）的存放位置。先建好并交给 gateway 用户：
# docker 初始化命名卷时会沿用镜像里该目录的属主，非 root 进程才写得进去。
RUN apk add --no-cache ca-certificates \
    && adduser -D -H -u 10001 gateway \
    && mkdir -p /data \
    && chown gateway:gateway /data

COPY --from=build /out/gateway /usr/local/bin/gateway

ENV TZ=Asia/Shanghai

# 非 root 运行：网关只需要发 HTTP 请求，不需要任何特权。
USER gateway

EXPOSE 8080

# 探针走 /livez（不鉴权）：容器里没有业务 token，只判断进程是否还活着。
# 端口从 GATEWAY_PORT 读，改了端口探针仍然有效。
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${GATEWAY_PORT:-8080}/livez" || exit 1

ENTRYPOINT ["/usr/local/bin/gateway"]
