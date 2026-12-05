# Hongguo Multi-TV Unified OpenAPI Server

<p align="center">
  <img src="docs/hongguo-icon.png" width="48" alt="Hongguo" />
  &nbsp;&nbsp;
  <img src="docs/douyin-icon.png" width="48" alt="Douyin" />
  &nbsp;&nbsp;
  <img src="docs/bilibili-icon.png" width="48" alt="Bilibili" />
  &nbsp;&nbsp;
  <img src="docs/youtube-icon.png" width="48" alt="YouTube" />
  &nbsp;&nbsp;
  <img src="docs/tiktok-icon.png" width="48" alt="TikTok" />
  &nbsp;&nbsp;
  <img src="docs/renren-icon.png" width="48" alt="Renren" />
  &nbsp;&nbsp;
  <img src="docs/tvbox-icon.png" width="48" alt="MyTV" />
</p>

<p align="center">
  <b>纯 Go 零 CGO 七大视频平台统一聚合 OpenAPI 3.1.1 服务端网关</b><br/>
  红果短剧 · 抖音 · 哔哩哔哩 · YouTube · TikTok · 人人视频 · MyTV（TVBox / 直播 / 网盘）
</p>

<p align="center">
  <a href="README.en.md">English</a> ·
  <a href="https://github.com/mariotong/hongguo-multi-tv">← 配套红果聚合 Android TV 客户端</a> ·
  <a href="LICENSE">Apache-2.0 License</a>
</p>

---

## 项目简介

**Hongguo Multi-TV OpenAPI Server** 是一套基于纯 **Go（`CGO_ENABLED=0`）** 编写的跨平台聚合视频网关服务。它将 **红果短剧、抖音、哔哩哔哩、YouTube、TikTok、人人视频、MyTV（TVBox 点播 / 直播 / WebDAV & OpenList 网盘）** 全部 **7 大平台**的发现流、聚合搜索、剧集详情、高清流解析、实时弹幕、分集评论、观看历史与统一账号授权收口为一套标准的 **OpenAPI 3.1.1（共 30 个 HTTP + WebSocket 端点）**。

部署在服务器后，配套的 **[红果聚合 Android TV 客户端（hongguo-multi-tv）](https://github.com/mariotong/hongguo-multi-tv)** 无需编译任何本地 `.so` 内核（安装包仅约 21 MB），多台电视、平板及命令行脚本即可共享服务端持久化的登录态与同源高速媒体流代理。

![OpenAPI 网关总览](docs/screenshots/01-openapi-overview.png)

| 客户端七平台统一接入效果 | 同源 1080P 流式代理与弹幕播放 |
| :---: | :---: |
| ![模式总览](docs/screenshots/02-mode-picker.png) | ![流式播放](docs/screenshots/03-stream-playback.png) |

---

## 系统架构

```mermaid
flowchart TB
    subgraph Clients["多终端接入层"]
        TV["Android TV / 平板客户端\n(hongguo-multi-tv)"]
        CLI["Python / curl CLI\n(scripts/multi_tv_api.py)"]
        Phone["手机扫码遥控页\n(/remote HTML + WS)"]
    end

    subgraph Gateway["Hongguo Multi-TV OpenAPI (127.0.0.1:18871)"]
        AuthGate["Bearer Key 鉴权层\n(单 Key 或 keys.json SHA-256 热加载)"]
        Router["双前缀路由 (/v1/* & /api/v1/*)\n+ OpenAPI 3.1.1 (/openapi.json)"]
        SessionPool["每客户端滑动播放会话池 (keepSessions=6)\n保障客户端双路预加载与当前播放零 404"]
        MediaProxy["同源零缓冲媒体流代理 (/v1/media/s/...)\nHTTP 206 Range / HLS m3u8 改写 / FLV 转流"]
        DataStore["服务端持久化存储 (data-dir)\n7 平台登录态 / 观看历史 / 断点秒数 / TV 设置"]
        YTSigner["常驻 Node.js + JSDOM 签名器\n(YouTube base.js n 解算 + WebPO poToken)"]
    end

    subgraph Adapters["七大平台协议适配器 (internal/*)"]
        M_HG["mode_hongguo\n(上游红果 OpenAPI + HEIC转JPEG + 互动/播放缓存)"]
        M_DY["mode_douyin\n(a_bogus 签名 / 推荐 / 直播)"]
        M_BL["mode_bili\n(WBI 签名 / 4K DASH / Protobuf 弹幕 / 三连)"]
        M_YT["mode_youtube\n(InnerTube + TVHTML5 OAuth + DASH 合成)"]
        M_TK["mode_tiktok\n(For You / 双语字幕解析 / 直播)"]
        M_RR["mode_renren\n(美剧剧集 / 多清晰度 / 字幕)"]
        M_TB["mode_tvbox\n(TVBox JSON/JAR / M3U 直播 / WebDAV / OpenList)"]
    end

    TV & CLI & Phone ==>|"HTTPS + Authorization: Bearer"| AuthGate --> Router
    Router --> SessionPool & MediaProxy & DataStore
    Router --> M_HG & M_DY & M_BL & M_YT & M_TK & M_RR & M_TB
    M_YT <--> YTSigner
```

---

## 七大平台能力矩阵

| 平台 (`mode`) | 频道浏览 / 榜单 | 聚合搜索 | 详情 / 选集 / 断点 | 播放流协议 | 弹幕 / 字幕 | 分集评论 / 互动 | 服务端登录方式 |
| :--- | :---: | :---: | :---: | :--- | :---: | :---: | :--- |
| **`hongguo`（红果短剧）** | 登录推荐 / 推荐 / 短剧 / 漫剧 / 热榜 / 收藏 / 点赞 / 历史 | ✅ | ✅（精确到集+秒，播完自动进下一集） | 1080P/720P/480P MP4 Range | VOD 弹幕 | 分集评论翻页 + 云端收藏读写 + 单集点赞量 | 复用上游红果 OpenAPI 会话 |
| **`douyin`（抖音）** | 推荐 / 精选 / 热门 / 直播 | ✅ | ✅ | Progressive MP4 / HLS 直播 | 直播实时弹幕 | 视频评论翻页 | 导入 Cookie / 手机扫码助手 |
| **`bili`（哔哩哔哩）** | 推荐 / 分区 / 热门 / 番剧 / 直播 | ✅ | ✅（多 P / 番剧选集） | 4K / 1080P60 DASH / HLS | 分段 VOD + 直播 WS | 评论翻页 + 点赞/投币/三连 | TV 扫码登录 / 导入 Cookie |
| **`youtube`（YouTube）** | 首页 / 订阅 / 音乐 / 新闻 / 课程 | ✅ | ✅ | 1080P+ DASH / Progressive | 多语言 + 自动双语字幕 | 视频评论 | Google TV 设备码 OAuth / Cookie |
| **`tiktok`（TikTok）** | For You 推荐 / 直播 | ✅ | ✅ | Progressive MP4 / FLV-HLS | 双语字幕轨（WebVTT/SRT） | 视频评论 | 导入 Cookie |
| **`renren`（人人视频）** | 首页 / 美剧 / 分类筛选 | ✅ | ✅（多季多集） | MP4 / HLS | 内嵌/外挂字幕 | 剧集评论 | TV 扫码登录 / 导入 Cookie |
| **`tvbox`（MyTV 影视）** | 多站点分类 / 电视直播分组 / 网盘目录 | ✅（多源并发） | ✅（多线路切换） | HLS / MP4 / 直链嗅探 | 外挂字幕 | 本地追剧收藏 | 免登录（手机远程推送订阅/网盘） |

---

## 核心工程特性

1. **同源零缓冲媒体与图片代理（防 Token 泄露 & 解决防盗链）**
   - 所有上游音视频流自动重写为同源 `/v1/media/s/{session}/{file}`，由服务端代发上游所需的 `Referer`、`User-Agent`、`Cookie` 与签名头，原生透传 `Range: bytes=...`（`HTTP 206`），并自动改写 HLS `.m3u8` 内部分片地址；**Bearer API Key 绝不向任何第三方 CDN 转发**。
   - **每客户端 6 会话滑动窗口（`keepSessions = 6`）**：按 `X-Client-Id` 独立维护活跃流会话池，客户端并发预取下一集与下一部剧时绝不挤掉当前正在播放的视频流。
   - **HEIC 海报自动兼容**：针对红果上游返回的签名 `.heic` 竖版封面，服务端自动改写并代理为高兼容性 `image/jpeg`，解决实体电视硬解不支持 HEIC 的空白封面问题。

2. **YouTube 服务端双重反风控播放引擎**
   - 内置常驻 `scripts/yt-signer/worker.js`（Node.js + JSDOM 环境），无需电视端 WebView 即可在服务端自动解算 YouTube `base.js` 的 `n` 限速签名并签发 BotGuard WebPO `poToken`（含缓存复用）。
   - 同时支持 Google TV 设备码 OAuth（`TVHTML5` 客户端回退 + 自动提取 `sts` 签名时间戳），有效绕过云主机机房 IP 常见的 `LOGIN_REQUIRED` 机器人校验。

3. **多客户端并发连接与实时同步**
   - 支持 `WS /v1/events` 实时事件总线与多设备并发反向桥接（按 `X-Client-Id` 隔离连接，互不踢线），手机打开扫码遥控页即可向指定电视实时发送按键、搜索词、代理配置与片源地址。

4. **灵活的 Bearer API Key 鉴权**
   - 支持通过环境变量 `MULTI_TV_API_KEY`（或 `--api-key-file`）配置单密钥；
   - 也支持通过 `--keys-json` 挂载包含 SHA-256 密钥摘要的 `keys.json`（按文件 `mtime` 实时热加载，撤销即时生效）。

---

## 接口总览（OpenAPI 3.1.1 · 30 Endpoints）

服务同时挂载 **`/v1/*`** 与 **`/api/v1/*`** 双前缀（下表以 `/v1` 为例）。除 `GET /health` 外，其余接口均需携带请求头 `Authorization: Bearer <YOUR_API_KEY>`。启动服务后可通过 `GET /openapi.json` 获取完整 OpenAPI 3.1.1 规范文档。

| 分类 | 方法与路径 | 说明 |
| :--- | :--- | :--- |
| **健康与规范** | `GET /health` | 免鉴权健康检查（返回启用平台列表与版本号） |
| | `GET /openapi.json` | 完整 OpenAPI 3.1.1 JSON 规范文档 |
| **模式与发现** | `GET /v1/modes` | 获取全部 7 大平台就绪状态、显示名与登录状态 |
| | `GET /v1/modes/{mode}/channels` | 获取指定平台的频道列表与筛选器定义 |
| | `GET /v1/modes/{mode}/feed` | 拉取频道瀑布流 / 货架 / 榜单 / 历史（支持 `channel`、`cursor`、`filter`） |
| | `GET /v1/modes/{mode}/detail` | 获取剧集详情、多线路分集列表、互动数与断点续播位置 |
| | `GET /v1/modes/{mode}/comments` | 获取视频或指定分集（如 `seriesId:videoId`）评论列表与游标翻页 |
| **聚合搜索** | `GET /v1/search` | 单平台或全平台并发搜索（`q`、`mode=all`、`cursor`） |
| | `GET /v1/search/suggest` | 热搜词、搜索联想词与历史搜索管理（支持 `DELETE` 清空） |
| **播放与互动** | `POST /v1/play` | 解析播放会话（返回同源 `streamUrl`、清晰度、分集、字幕、弹幕与续播点） |
| | `POST /v1/play/progress` | 上报播放进度（秒数、集数、`finished` 完成标记） |
| | `POST /v1/play/interact` | 点赞、收藏/追剧、投币、一键三连、关注操作 |
| | `GET /v1/media/s/{session}/{file}` | 同源零缓冲媒体流代理（支持 `HTTP 206 Range`、HLS、DASH、直播流） |
| | `GET /v1/danmaku` · `WS /v1/danmaku/ws` | 点播分段弹幕拉取与直播实时弹幕 WebSocket |
| | `GET /v1/image` | 同源封面图片代理与格式兼容改写 |
| **统一认证** | `GET /v1/auth/status` | 查看全部平台当前服务端登录账号状态 |
| | `POST /v1/auth/{mode}/qr/start` | 发起扫码 / TV 设备码登录流程 |
| | `GET /v1/auth/{mode}/qr/poll` | 轮询扫码授权结果并自动持久化至服务端 |
| | `POST /v1/auth/{mode}/import` | 直接导入平台 Cookie / Token 凭证至服务端 |
| | `POST /v1/auth/{mode}/logout` | 退出并清除指定平台服务端凭证 |
| **历史与设置** | `GET /v1/hub/history` · `DELETE` | 跨 7 平台统一「继续观看」历史查询与单条删除 |
| | `GET /v1/settings` · `PUT` | 读取与更新服务端全局播放/弹幕/字幕/OpenAPI 设置 |
| **MyTV 扩展** | `GET /v1/tvbox/sources` · `POST .../activate` · `DELETE` | 管理与切换 TVBox 点播源、M3U 直播源、WebDAV / OpenList 网盘源 |
| | `GET /v1/tvbox/disk/list` · `GET /v1/tvbox/live` | 浏览网盘目录树与获取分组电视频道列表 |
| **事件与伴侣** | `WS /v1/events` | 实时事件推送（登录成功、手机搜词、远程投屏、片源更新） |
| | `GET /v1/companion/*` · `WS /v1/native/bridge` | 局域网桌面伴侣发现/配对与辅助签名桥接 |

---

## 快速开始与生产部署

### 1. 本地编译与启动

需要 **Go 1.24+**（如需启用服务端 YouTube 自动签名器，建议同时安装 **Node.js 20+**）。

```bash
git clone https://github.com/mariotong/hongguo-multi-tv-openapi.git
cd hongguo-multi-tv-openapi

# 1. 运行核心单元测试
go test ./internal/core/... ./internal/hgopenapi/... ./cmd/openapi-server/...

# 2. 编译零 CGO 纯静态服务端二进制
./scripts/build-openapi-server.sh

# 3. （可选）安装 YouTube 服务端 JSDOM 签名器依赖
cd scripts/yt-signer && npm install && cd ../..

# 4. 启动服务（监听 127.0.0.1:18871）
MULTI_TV_API_KEY="replace-with-your-strong-bearer-key" \
HONGGUO_API_BASE="http://127.0.0.1:18868" \
HONGGUO_API_KEY="replace-with-your-hongguo-key" \
./build/openapi-server/hongguo-multi-tv-openapi-$(go env GOOS)-$(go env GOARCH) \
  --listen 127.0.0.1 \
  --port 18871 \
  --data-dir ./data \
  --cache-dir ./cache
```

### 2. 命令行调试（`curl` 与内置 CLI）

```bash
# 免鉴权健康检查
curl -s http://127.0.0.1:18871/health | jq .

# 使用内置 Python CLI 工具测试各平台接口
export MULTI_TV_OPENAPI_URL="http://127.0.0.1:18871"
export MULTI_TV_API_KEY="replace-with-your-strong-bearer-key"

python3 scripts/multi_tv_api.py modes
python3 scripts/multi_tv_api.py feed hongguo --channel recommend
python3 scripts/multi_tv_api.py feed bili --channel home
python3 scripts/multi_tv_api.py search "庆余年" --mode all
python3 scripts/multi_tv_api.py play hongguo 7589041699848293401 --ep 0 --quality 1080
```

### 3. Linux 生产环境部署（systemd + Nginx）

仓库 `deploy/` 目录已附带生产级模板：
- **[deploy/hongguo-multi-tv-openapi.service](deploy/hongguo-multi-tv-openapi.service)**：`systemd` 守护单元模板（最小权限 `NoNewPrivileges=true`、私有环境变量文件 `/etc/hongguo-multi-tv-openapi.env`）。
  - 若部署在开启 **SELinux (`Enforcing`)** 的发行版（如 Oracle Linux / RHEL / Rocky），使用 `install -m 755` 安装二进制至 `/opt/hongguo-multi-tv-openapi/`，避免从 `/tmp` 直接 `mv` 携带 `user_tmp_t` 标签导致 `203/EXEC`。
  - 如需启用 YouTube 签名器，将 `node` 与 `scripts/yt-signer/{worker.js,node_modules}` 放置于 `/opt/hongguo-multi-tv-openapi/yt-signer/`，服务端会自动发现并常驻复用。
- **[deploy/nginx-multi-tv.conf](deploy/nginx-multi-tv.conf)**：Nginx HTTPS 反向代理配置（已针对 `/v1/media/s/...` 关闭 `proxy_buffering` 实现零缓冲 `Range` 透传，并支持 `/v1/events` 与 `/v1/danmaku/ws` WebSocket 升级）。

---

## 目录结构

```text
hongguo-multi-tv-openapi/
├── cmd/
│   ├── openapi-server/        # 独立七平台统一 OpenAPI 服务端主入口 (main.go)
│   └── tvcore/                # 可选 JNI 本地桥接入口
├── internal/
│   ├── core/                  # 统一路由、OpenAPI 3.1.1 生成器、7 平台适配器、流代理、会话池与设置
│   ├── hgopenapi/             # 上游红果 OpenAPI 客户端（同源鉴权、分集评论、互动与高清流）
│   ├── bili/                  # 哔哩哔哩协议客户端（WBI 签名、DASH、Protobuf 弹幕、扫码登录）
│   ├── dy/                    # 抖音协议客户端（推荐流、搜索、评论、直播流与弹幕）
│   ├── yt/                    # YouTube 协议客户端（InnerTube、TVHTML5 OAuth、DASH 合成）
│   ├── tiktok/                # TikTok 协议客户端（推荐流、双语字幕轨、直播）
│   ├── rr/                    # 人人视频协议客户端
│   ├── tvbox/                 # TVBox 多源订阅、M3U 直播、WebDAV / OpenList 网盘引擎
│   ├── media/                 # HTTP Range 流中继、HLS 改写与 FLV 转封装
│   ├── sign/                  # 各平台请求签名算法
│   ├── netproxy/              # 运行时出站 HTTP/SOCKS5 代理管理
│   ├── hub/                   # 跨平台统一观看历史存储
│   └── companion/             # 局域网伴侣发现与配对协议
├── deploy/
│   ├── hongguo-multi-tv-openapi.service
│   └── nginx-multi-tv.conf
├── scripts/
│   ├── build-openapi-server.sh
│   ├── multi_tv_api.py
│   └── yt-signer/             # 常驻 JSDOM YouTube 签名工作进程 (worker.js + package.json)
├── docs/
│   ├── screenshots/
│   └── tv-core-contract.md    # REST + WebSocket 完整通信契约规范
├── .env.example
└── LICENSE                    # Apache License 2.0
```

---

## 致谢与开源协议

- 本项目核心多平台协议层基于 [MyDouyin](https://github.com/margbug01/MyDouyin) 衍生改造，新增了完整的七平台统一 **OpenAPI 3.1.1 服务端（`cmd/openapi-server`）**、**红果自建 OpenAPI 深度适配器（`internal/hgopenapi` + `mode_hongguo`）**、**同源零缓冲媒体代理与 6 会话预取池**、**YouTube 常驻 JSDOM 签名器 + TV OAuth 双引擎**以及 **SHA-256 多密钥热加载鉴权**。
- 本仓库基于 **[Apache License 2.0](LICENSE)** 开源发布。仅供个人学习与技术研究使用，严禁用于任何商业或侵权用途。
