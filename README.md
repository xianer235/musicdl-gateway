# musicdl-gateway

App 与 music-dl 之间的聚合网关。App 只跟它说话，由它维护上游管理员登录态、把上游 HTML 解析成统一 JSON、代理音频流。

## 相关文档

| 文档 | 位置 |
| --- | --- |
| 总方案（App + 网关整体架构） | `~/Documents/code/CyShineMusic-iOS/docs/03-技术方案.md` |
| 网关接口清单与约定 | `~/Documents/code/CyShineMusic-iOS/docs/02-网关功能清单.md` |
| 当前实现进度 | `~/Documents/code/CyShineMusic-iOS/docs/04-开发进度.md` |

> 接口的实际行为**以本仓代码为权威**，上面文档是契约摘要。改接口时两边一起改。

## 当前进度

版本号以 git tag 为准（`git tag --sort=-creatordate | head -1`）。

阶段一、二已完成：

- 配置全部走环境变量，启动时校验，错误信息可直接照着改
- JSON lines 结构化日志（含 requestId、路径、状态码、耗时、来源 IP；不记 token 与 Cookie）
- 统一错误体 `{"error":{"code","message","hint","requestId"}}`，错误码与 `02` 文档 I 节一致
- `GET /livez`、`GET /healthz`、`GET /api/version`
- **C1**：启动即登录 music-dl，持有 Cookie；上游返回未登录信号时自动重登一次再重试；重登失败进入冷却并让 healthz 变红
- GitHub Actions 推 tag 自动构建多架构镜像 → `ghcr.io/xianer235/musicdl-gateway`
- **D1** `GET /api/library/tracks`：整库缓存在内存（5 分钟），支持 `offset/limit/q/sort`
- **B2** `GET /api/stream/{token}`：音频流透传，**完整支持 Range**（206 + Content-Range）

已实现能力（探索 / 播放 / 存 NAS）：

- **A1** `GET /api/search?q=&type=song|playlist|album&sources=`：上游 HTML → JSON，多源由上游并发、部分成功
- **A2/A3** `GET /api/toplists`、`GET /api/toplists/{source}/{id}`：榜单列表与详情
- **A4/A5/A6/A7/A8**：推荐、我的歌单、分类、歌单详情、专辑详情
- **B1** `GET /api/play/{source}/{id}`：inspect 预检 + 并发换源（score ≥ 0.75）+ 签发网关流地址。**所有平台都走它，App 不再需要 JS 音源**
- **B6** `POST /api/tracks/probe`：批量问「这些歌能不能播」。单批 50 首、并发 4、整批 25 秒预算；每首走与 B1 相同的解析链路，所以结论等于播放结果。返回三态 `ok/dead/unknown`（`unknown` 是限流弱网，不下结论）。结论缓存 12 小时（能播）/ 6 小时（不能播），B1 命中缓存直接签发地址，省掉一次预检
- **B3** `GET /api/lyric/{source}/{id}`：歌词（本地曲目自动读内嵌/sidecar）
- **B4** `POST /api/play-feedback`：24 小时失败黑名单
- **C2/C3/C4/C5**：`POST /api/downloads`（入队）、`POST /api/downloads/container`（整单）、`GET /api/downloads`（队列）、`POST /api/downloads/{id}/{action}`（取消/重试）
- **C6** `GET /api/downloads/history`：下载历史（上游 `/music/api/downloads/records` 归一化）
- **C7** 点播自动入库：App 每次播放时带 `autoSave=1` 才入队（同一首 10 分钟内只提交一次）。服务端没有全局开关，环境变量 `AUTO_SAVE_ON_PLAY` 已移除。
- **F3** 按「IP + 令牌」限流（默认 120 次/分钟，`/api/cover`、`/api/stream` 豁免）
- **D3** 封面地址支持 URL 签名 `tk`：系统播放器/锁屏卡无需 Authorization 头也能加载封面
- **D2/D4** `GET /api/library/collections`、`POST /api/library/refresh`
- **D5** `DELETE /api/library/tracks/{id}`：删除 NAS 上的曲目。只接受曲库缓存里已有的 id，路径与「文件必须在下载目录内」由上游校验；成功后作废整库缓存。上游对「文件已不存在」回 400，网关翻成 404 而不是 502——删歌撞到已删文件不是「连不上 NAS」
- **D3 补全**：`GET /api/cover?id=` 走上游 `/music/local_music/cover`，本地曲目按 id 取内嵌封面/同名图片。**本地曲目一律按 id 取**——上游列表里的 cover 字段是相对路径或内网地址，走 `/api/cover?url=` 必然被校验拦掉（0.5.1 及之前 NAS 曲目封面全空就是因为这个）
- **D3 在线兜底**（0.5.2）：本地曲目既没有内嵌封面也没有同名图片时，按「歌名 + 歌手」去在线库匹配一张，命中后按「歌名+歌手」缓存（命中 7 天 / 未命中 10 分钟）。歌词同理：`/api/lyric/local/{id}` 上游没有内嵌/同名 lrc 时在线补一份。**只在那首歌被播放时触发，不做整库预匹配**
- **G2** `GET /api/selfcheck`：三个固定用例验证上游页面结构（搜索 ≥20 首、榜单 ≥7 分组、库非空）

未做（P1/P2，按方案）：E 平台账号扫码登录、缓存分层。

## 环境变量

| 变量 | 必填 | 默认 | 说明 |
| --- | --- | --- | --- |
| `GATEWAY_TOKEN` | 是 | — | 下发给 App 的 Bearer 令牌，至少 16 字符 |
| `MUSICDL_ADMIN_USERNAME` | 是 | — | music-dl 管理员账号 |
| `MUSICDL_ADMIN_PASSWORD` | 是 | — | 同上，密码里的空格会保留 |
| `MUSICDL_BASE_URL` | 否 | `http://music-dl:8080` | 上游地址，同 compose 服务名即可 |
| `GATEWAY_PORT` | 否 | `8080` | 容器内监听端口 |
| `MUSICDL_TIMEOUT` | 否 | `10s` | 单次上游请求超时（Go 时长格式） |
| `MUSICDL_SWITCH_THRESHOLD` | 否 | `0.75` | B1 换源分数阈值，低于此分不换（《稻香》→ Demo 是 0.53） |
| `GATEWAY_LOG_LEVEL` | 否 | `info` | `debug` / `info` / `warn` / `error` |
| `GATEWAY_RATE_LIMIT_PER_MIN` | 否 | `120` | 每客户端（IP + 令牌）每分钟请求上限；`0` 关闭。`/api/cover`、`/api/stream` 不受限 |
| `GATEWAY_DATA_DIR` | 否 | — | App 备份（歌单）的存放目录，建议 `/data` 并挂一个卷；不配则该接口返回 503 |
| ~~`AUTO_SAVE_ON_PLAY`~~ | — | — | 已移除。改由 App 设置控制：播放请求带 `autoSave=1` 才入库 |
| `TZ` | 否 | `Asia/Shanghai` | 容器时区，只影响日志里的时间戳 |

这些值**直接写在 compose 文件的 `environment:` 里**，不需要 `.env`。`docker-compose.yml` 里已经填好默认值，通常只改 `GATEWAY_TOKEN` 和 `MUSICDL_ADMIN_PASSWORD` 两行。

缺 `GATEWAY_TOKEN` 会直接启动失败（宁可起不来，也不要跑出一个用默认令牌的服务）。
没配账号密码仍能启动，但 healthz 显示 `degraded`，后续下载类接口会返回 503 —— 方便你一眼看出是"配置没填"而不是"程序坏了"。

### 备份目录（App 歌单备份）

配了 `GATEWAY_DATA_DIR` 之后，备份写在 `<目录>/app-state/<名字>.json`，
例如 `/data/app-state/playlists.json`。**没配就一个文件都不会生成**，
`/api/app-state/*` 直接返回 503 —— 宁可报错，也不假装存上了。

`/healthz` 里有一段 `storage` 回答"现在到底能不能存"，App 的备份页直接显示它：

```json
"storage": { "configured": true, "writable": true, "path": "/data/app-state" }
```

| 情况 | 字段 | 含义 |
|---|---|---|
| 没设环境变量 | `configured: false` | 容器里没有数据卷，备份无处可存 |
| 目录建不出 / 写不进 | `writable: false` + `problem` | **多半是权限**，见下 |
| 正常 | `configured: true, writable: true` | 备份文件就在 `path` 里 |

**权限这一条最容易踩**：镜像以 uid `10001`（非 root）运行。

- 用命名卷（`volumes: - gateway-state:/data`）：docker 会沿用镜像里 `/data`
  的属主，**不用额外处理**；
- 用 bind mount（`- ./gateway-data:/data`）：宿主机新建的目录属主是 root，
  容器里写不进，先 `sudo chown -R 10001:10001 ./gateway-data`。

## 本机跑起来（不需要 NAS）

需要 Go 1.22+。本机装在 `~/development/go`，PATH 已加进 `~/.zshrc`。

```bash
# 终端 1：假上游（模拟 music-dl 的登录行为）
go run ./tools/fake-musicdl -addr 127.0.0.1:18080 -user admin -pass admin

# 终端 2：网关指向假上游
export MUSICDL_BASE_URL=http://127.0.0.1:18080
export MUSICDL_ADMIN_USERNAME=admin
export MUSICDL_ADMIN_PASSWORD=admin
export GATEWAY_TOKEN=dev-token-0123456789abcdef
export GATEWAY_PORT=18090
go run ./cmd/gateway
```

验收四条：

```bash
# 1. 不带令牌 → 401 unauthorized
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18090/healthz

# 2. 带令牌 → status=ok，auth.valid=true
curl -s -H "Authorization: Bearer dev-token-0123456789abcdef" \
     http://127.0.0.1:18090/healthz

# 3. 让上游会话全部失效，模拟"music-dl 重启"
curl -s http://127.0.0.1:18080/__expire

# 4. 停掉假上游后，healthz 应变 degraded 且 reachable=false
#    restart 假上游后 reachable 自动恢复
```

自动重登本身在阶段一没有业务接口可触发（healthz 的探测刻意不碰登录态，否则每次探活都会误判成"会话失效"），由测试覆盖：

```bash
go test ./internal/upstream -run 'Relogin|Concurrent' -v
```

## 部署到 NAS

网关必须和 music-dl 在**同一个 compose** 里，才能用服务名 `music-dl` 直连。

### 1. 合并 compose

打开你现有的 music-dl compose 文件，把本仓库 `docker-compose.yml` 里的 `gateway:` 整段粘贴到 `services:` 下面（`music-dl` 段不要动）。
粘贴后网关会自动加入该 compose 的默认网络，`http://music-dl:8080` 天然可达。

注意 `depends_on` 不需要加：网关启动时不阻塞等上游，连不上会自己每 60 秒重试并在 healthz 里显示状态。

两个文件的分工：

| 文件 | 用途 |
| --- | --- |
| `docker-compose.yml` | **要粘贴的就是这段**，只有 `gateway:` 一个服务 |
| `compose.example.yml` | 参考示例，展示合并后的完整样子、自定义网络、以及「网关独立成一份 compose」的写法 |

**如果你的 compose 里已经有 `networks:` 段**，粘贴后还要给 `gateway` 补上网络名，否则两个服务在不同网络里，`http://music-dl:8080` 会报 `no such host`：

```yaml
  gateway:
    # ...其余不变
    networks:
      - musicdl          # 换成你 music-dl 段里写的那个网络名
```

拿不准就用这条命令看 music-dl 实际在哪个网络：

```bash
docker inspect music-dl --format '{{range $k,$v := .NetworkSettings.Networks}}{{$k}} {{end}}'
```

**如果 music-dl 的服务名不叫 `music-dl`**（比如叫 `musicdl`），把粘贴进去那段里的这一行改掉：

```yaml
      MUSICDL_BASE_URL: http://musicdl:8080
```

### 2. 改两行配置

就在刚粘贴的那段里，改这两行：

```yaml
      # ① 网关令牌：随便敲一串字母数字，30 位左右。App 里要填同一个值
      GATEWAY_TOKEN: musicdl-gw-CHANGE-ME-20261103
      # ② music-dl 的管理员密码
      MUSICDL_ADMIN_PASSWORD: CHANGE-ME
```

其余都有默认值，不用动。密码里如果含 `$` 号，要写成 `$$`（compose 会把单个 `$` 当变量引用）。

**这个 compose 文件现在含明文密码，别提交到公开仓库。**

### 3. 拉镜像启动

镜像由 GitHub Actions 自动构建并推送到 GHCR，**NAS 上不需要编译**：

```bash
docker compose pull gateway
docker compose up -d gateway
```

默认拉 `latest`。想锁版本就把那段的 `image:` 改成具体版本：

```yaml
    image: ghcr.io/xianer235/musicdl-gateway:0.1.0
```

镜像同时提供 `linux/amd64` 和 `linux/arm64`，Docker 会自动挑匹配的那份，不用管 NAS 是什么架构。

### 4. 发新版

```bash
git tag v0.1.0          # 版本号自增
git push origin v0.1.0  # 触发 GitHub Actions 构建
```

推完去 Actions 页面看进度（约 2 分钟）。构建成功会产出这几个 tag：

| tag | 用途 |
| --- | --- |
| `0.1.0` | 精确版本，生产用这个 |
| `0.1` | 小版本线，自动跟到 0.1.x |
| `latest` | 最新 tag |
| `main` / `sha-abc1234` | 每次推 main 都出，用于试未发版的功能 |

NAS 上升级：

```bash
docker compose pull gateway && docker compose up -d gateway
```

### 5. 改代码后本地验证

镜像地址在 compose 里是写死的，本地验证时直接把它改成自建标签：

```bash
docker build -t musicdl-gateway:local .
# 把 compose 里的 image: 临时改成 musicdl-gateway:local，然后
docker compose up -d gateway
```

验证完记得改回 `ghcr.io/xianer235/musicdl-gateway:latest`。

### 6. 验收

```bash
# TOKEN 换成你 compose 里填的那个 GATEWAY_TOKEN
TOKEN=musicdl-gw-CHANGE-ME-20261103

curl -s http://127.0.0.1:8090/livez                     # ok
curl -s -o /dev/null -w '%{http_code}\n' \
     http://127.0.0.1:8090/healthz                     # 401（没带令牌，正常）
curl -s -H "Authorization: Bearer $TOKEN" \
     http://127.0.0.1:8090/healthz                     # 见下方示例
```

期望输出：

```json
{
  "status": "ok",
  "version": "0.1.0",
  "uptimeSeconds": 12,
  "upstream": {
    "reachable": true,
    "statusCode": 200,
    "latencyMs": 3,
    "version": null,
    "auth": { "configured": true, "valid": true, "lastLoginAt": "2026-12-03T05:30:00+08:00" }
  }
}
```

看到 `status: ok` 且 `auth.valid: true`，阶段一的验收就过了。

### 7. 阶段二验收（本地库与播放）

**最简单的方式：浏览器打开自检页**（不需要任何命令行工具）

```
https://你的网关域名/player
```

如果网关只在内网，就是 `http://NAS的IP:8090/player`。

打开后：

1. 输入 `GATEWAY_TOKEN`，点「连接」
2. 顶部会显示三行状态：网关版本、上游可达、music-dl 登录态
3. 下面自动列出你的本地歌曲，点任意一首就能播放
4. **拖一下进度条**，能正常跳转就说明 Range 透传没问题（这是播放器做 seek 的唯一依赖）

页面里三项状态都是绿色，并且能听到声音，阶段二就验收完了。

**也可以走命令行**（判断更细）：

```bash
TOKEN=你填的 GATEWAY_TOKEN
B=http://127.0.0.1:8090

# 1) 本地库列表：应看到 total=1128（你库里的数量）和一部分歌曲
curl -s -H "Authorization: Bearer $TOKEN" "$B/api/library/tracks?limit=3"

# 2) 搜一首歌
curl -s -H "Authorization: Bearer $TOKEN" "$B/api/library/tracks?q=晚安"

# 3) 取播放地址（把 id 换成上一步返回的 id）
curl -s -H "Authorization: Bearer $TOKEN" "$B/api/play/local/<id>"
# 返回里有 url 和 path，url 可以直接丢给播放器

# 4) 验证 Range：必须是 206 且 Content-Range 正确
curl -s -o /dev/null -D - -r 0-1023 "<上一步的 url>" | head -6
```

第 4 步看到 `HTTP/1.1 206` 和 `Content-Range: bytes 0-1023/11570217` 就说明
进度条能拖了 —— 这是播放器做 seek 的唯一依赖。

> 通过 `https://` 域名访问时，`url` 里的协议要显示 `https`。它靠反代的
> `X-Forwarded-Proto` 判断；如果显示成 `http://`，iOS 的 ATS 会拒绝播放，
> 需要在反代里补 `proxy_set_header X-Forwarded-Proto $scheme;`。

## 接口约定

| 端点 | 鉴权 | 说明 |
| --- | --- | --- |
| `GET /livez` | 否 | 进程存活，供容器探针。只回 `ok` |
| `GET /healthz` | 是 | 网关版本、上游可达性、登录态 |
| `GET /api/version` | 是 | 网关版本 |
| `GET /api/library/tracks` | 是 | 本地库列表，`offset`/`limit`/`q`/`sort` |
| `GET /api/library/collections` | 是 | 本地歌单列表（只读） |
| `GET /api/library/collections/{id}/songs` | 是 | 歌单内曲目 |
| `POST /api/library/refresh` | 是 | 触发上游重新扫描本地库 |
| `GET /api/play/{source}/{id}` | 是 | **取播放地址**，所有平台通用，返回带签名的 `url` |
| `GET /api/lyric/{source}/{id}` | 是 | 歌词，无歌词返回 `{"lrc":null}` |
| `POST /api/play-feedback` | 是 | 上报播放失败，24h 内不再重试该曲 |
| `GET /api/stream/{token}` | **否** | 音频流，令牌在 URL 里 |
| `GET /api/app-state/{name}` | 是 | 读 App 备份（目前只有 `playlists`），没有备份时返回 `rev=0`、`data=null` |
| `PUT /api/app-state/{name}` | 是 | 写 App 备份，body `{baseRev, data}`；`baseRev` 对不上返回 409 + 服务器当前那份 |
| `GET /api/cover?url=` | 是 | 在线封面代理，拒绝内网地址 |
| `GET /api/cover?id=` | 是 | 本地曲目封面（内嵌标签 / 同名图片） |
| `GET /api/search?q=&type=&sources=` | 是 | 搜索，`type=song\|playlist\|album` |
| `GET /api/toplists` | 是 | 榜单列表，按平台分组 |
| `GET /api/toplists/{source}/{id}` | 是 | 榜单曲目，支持分页 |
| `GET /api/playlists/{source}/{id}` | 是 | 歌单详情，支持分页 |
| `GET /api/albums/{source}/{id}` | 是 | 专辑详情 |
| `GET /api/recommend` / `GET /api/user-playlists` | 是 | 推荐歌单 / 平台我的歌单 |
| `GET /api/playlist-categories` / `GET /api/category-playlists` | 是 | 歌单分类与分类下歌单 |
| `POST /api/downloads` | 是 | 存到 NAS：单曲/批量入队 |
| `POST /api/downloads/container` | 是 | 整单入队 |
| `GET /api/downloads?status=&page=` | 是 | 下载队列，`progressMode=status` 不伪造百分比 |
| `POST /api/downloads/{id}/{retry\|cancel}` / `DELETE /api/downloads/{id}` | 是 | 队列操作 |
| `GET /api/selfcheck` | 是 | 解析自检，验证上游页面结构没变 |
| `GET /player` | 否 | 内置自检页，浏览器里填令牌即可听歌 |

### 为什么 `/api/stream` 不校验 Bearer

它的凭证就是 URL 里的签名：`/api/play` 用 `GATEWAY_TOKEN` 派生出的 HMAC 密钥签发，
载荷含曲目参数和 10 分钟后的过期时间，篡改任何一个字符都会 401。

这样做是因为 iOS 的 `AVPlayer` 设自定义请求头要绕 `AVURLAsset` 的 options，
链路多一层坑；而签名 URL 播放器、下载器、外部播放器都能直接用，和 S3 预签名一个思路。

代价是 URL 泄露即可播放 10 分钟。所以令牌短、只含曲目参数、不含任何账号信息。

### 本地库缓存

`/api/library/tracks` 首次请求会向上游翻页拉全量（实测 1128 首 = 2 次请求，约 0.7 秒），
之后 5 分钟内走内存缓存。缓存的意义不只是省请求：`/api/play` 只收到一个 `id`，
要靠缓存补齐 `name/artist/extra` 才能拼出上游的流地址，否则每次播放都得重扫全库。

上游临时挂掉时会继续用旧缓存（列表少几首新歌），而不是让 App 直接打不开。

`/healthz` **无论上游好坏都返回 HTTP 200**，健康状态放在 body 的 `status` 字段。
原因：App 的「测试连接」要靠状态码分辨三类失败 —— 401 令牌错、200+`degraded` 网关通而上游不通、请求根本发不出去则是地址填错。用 503 会让这三种情况糊成一个。

## 已知限制（有意为之，不是 bug）

1. **`auth.valid` 是被动判定**：music-dl 没有"查询当前登录是否有效"的只读接口，网关只能依据"上次登录成功 + 之后没被上游拒绝过"来推断。如果上游重启导致会话失效，healthz 可能短暂显示 `valid: true`，直到下一次真正需要登录的请求自动重登。不做假探测，是因为唯一能探的页面本来就是登录墙，探一次就会误判一次。
2. **上游版本给 `null`**：music-dl 未提供版本接口，不编造。
3. **`/healthz` 会真的请求一次上游**（`GET /music`，3 秒超时）。频繁探活会带来额外请求，容器探针请用 `/livez`。
4. **镜像约 23MB**，比方案里"<20MB"略高。多出来的主要是 alpine 的 busybox —— 留着是为了出问题时能 `docker exec -it musicdl-gateway sh` 进去看。换 distroless/scratch 能压到 15MB 以下，但会同时失去 shell 和 wget 探针，不值得。

## 目录结构

```
cmd/gateway/          程序入口（配置、日志、启动、优雅关闭）
cmd/                  预留其他可执行
internal/config/      环境变量解析与校验
internal/httpx/       统一 JSON/错误体、中间件（requestId、日志、鉴权、panic）
internal/upstream/    上游客户端 + 登录态维护（C1）
internal/server/      路由与 /healthz
tools/fake-musicdl/   本地联调用的假上游
```
