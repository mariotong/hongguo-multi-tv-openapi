# MyDouyin Android TV Core Contract (v1)

本契约是 **Worker 1（Go Core + Companion + NDK `.so`）** 与 **Worker 2（Android TV Kotlin Compose + Media3）** 之间唯一的接口真相源。双方严格按本文件实现，禁止擅自改名字段或路径。

## 1. 仓库文件所有权边界（零重叠）

| 角色 | 唯一可修改/新增路径 | 禁止触碰路径 |
|---|---|---|
| **Worker 1（Go Core + Companion）** | `internal/media/**`, `internal/netproxy/**`, `internal/core/**`, `internal/companion/**`, `internal/app/**`（仅伴侣服务端最小接线）, `cmd/tvcore/**`, `scripts/build-android-tv-core.sh`, `go.mod`, `go.sum` | `tv/android/**`, `scripts/build-android-tv.sh` |
| **Worker 2（Android TV 原生壳）** | `tv/android/**`, `scripts/build-android-tv.sh` | `internal/**`, `cmd/**`, `go.mod`, `go.sum`, `scripts/build-android-tv-core.sh` |

## 2. 本机 Android 工具链路径（已实测）

- `JAVA_HOME=/opt/homebrew/opt/openjdk@21/libexec/openjdk.jdk/Contents/Home`（OpenJDK 21）
- `ANDROID_HOME=/opt/homebrew/share/android-commandlinetools`
- `ANDROID_NDK_HOME=/opt/homebrew/share/android-commandlinetools/ndk/30.0.16248370`
- NDK Clang：`toolchains/llvm/prebuilt/darwin-x86_64/bin/aarch64-linux-android23-clang` 与 `armv7a-linux-androideabi23-clang`
- Android Platforms：`android-37.2`；Build Tools：`35.0.0` / `36.0.0`；Gradle：`/opt/homebrew/bin/gradle`
- 目标：`minSdk = 23`（Android 6.0），`compileSdk = 37.2`，`targetSdk = 35`，ABI = `arm64-v8a` + `armeabi-v7a`，16 KB ELF 页对齐 (`-Wl,-z,max-page-size=16384`)。
- Android TV 的 Go HTTPS 客户端使用内嵌 CA 根证书包，覆盖 Android 6 系统根证书缺失的问题。Go 内核只信任该证书包中的根，Android 系统和用户安装的根证书由原生 Android 客户端按平台规则处理。

## 3. 极薄 JNI 契约（`libmydouyin_core.so`）

Kotlin 类：`dev.margbug.mydouyin.tv.core.CoreBridge`

```kotlin
package dev.margbug.mydouyin.tv.core

object CoreBridge {
    init {
        System.loadLibrary("mydouyin_core")
    }
    external fun startCore(dataDir: String, cacheDir: String, configJson: String): String
    external fun stopCore()
    external fun trimMemory(level: Int)
}
```

对应 C/JNI 导出函数（`cmd/tvcore`）：
- `Java_dev_margbug_mydouyin_tv_core_CoreBridge_startCore`
- `Java_dev_margbug_mydouyin_tv_core_CoreBridge_stopCore`
- `Java_dev_margbug_mydouyin_tv_core_CoreBridge_trimMemory`

### `startCore` 入参 `configJson`
```json
{
  "deviceId": "android-tv-uuid",
  "deviceName": "客厅电视",
  "appVersion": "0.2.72-tv",
  "systemProxy": "",
  "enableRemoteWeb": true,
  "apiPort": 0,
  "remotePort": 0
}
```

### `startCore` 返回 JSON
```json
{
  "apiBaseUrl": "http://127.0.0.1:43210",
  "mediaBaseUrl": "http://127.0.0.1:43211",
  "remoteWebUrl": "http://192.168.1.100:43212/remote",
  "token": "64-hex-random-token",
  "error": ""
}
```
- `startCore` 幂等：若已启动直接返回当前实例信息。
- `stopCore` 幂等：优雅保存状态并关闭监听。
- `trimMemory(level)`：收到 Android `ComponentCallbacks2.TRIM_MEMORY_*` 时释放图片/预热缓存并调用 `debug.FreeOSMemory()`。

## 4. 鉴权与通用错误格式

- 所有 `/api/v1/*` HTTP 请求必须携带：`Authorization: Bearer <token>`
- WebSocket 连接携带 `?token=<token>`（或 `Authorization: Bearer <token>`）
- 非 2xx 错误统一返回 JSON：
```json
{
  "error": {
    "code": "need_login",
    "message": "需要登录哔哩哔哩后查看动态",
    "action": "login"
  }
}
```
`action` 取值：`"none" | "login" | "proxy" | "companion" | "retry"`。

## 5. 核心领域 JSON 模型

### `Mode`
`"tvbox" | "bili" | "hongguo" | "renren" | "youtube" | "douyin" | "tiktok"`

### `ModeInfo`
```json
{
  "id": "tvbox",
  "name": "MyTV",
  "label": "影视",
  "accentColor": "#0EA5E9",
  "isVertical": false,
  "ready": true,
  "signedIn": false,
  "needsLogin": false,
  "needsProxy": false
}
```

### `MediaCard`
```json
{
  "source": "bili",
  "id": "BV1xx411c7mD",
  "title": "标题",
  "subtitle": "副标题或更新时间",
  "author": "UP主/导演",
  "authorId": "12345",
  "cover": "https://...",
  "coverFormat": "auto",
  "aspect": "16:9",
  "badge": "4K · 12集全",
  "score": "9.2",
  "durationSec": 620,
  "progressSec": 145,
  "episode": 2,
  "totalEpisodes": 12,
  "ref": 0,
  "isLive": false,
  "isVertical": false,
  "watchedAt": "2026-12-03T18:00:00Z",
  "extra": {}
}
```
- `coverFormat`: `"auto" | "heic"`（红果等加密/HEIC 封面可标 `"heic"`，也可由 Go Core 提供 `/api/v1/image?url=...&source=...` 代理避免防盗链 Referer/代理问题！Kotlin Coil 统一请求 `cover` 或代理 URL）。
- `aspect`: `"16:9" | "2:3" | "3:4" | "9:16"`。

### `ChannelTab` / `FilterGroup` / `Shelf` / `FeedPage`
```json
{
  "channels": [
    { "id": "discover", "title": "发现", "kind": "shelves" },
    { "id": "live", "title": "直播", "kind": "live" }
  ]
}
```
`kind`: `"shelves" | "grid" | "short_feed" | "live" | "mine" | "sources" | "disk"`。

`FeedPage`:
```json
{
  "hero": null,
  "shelves": [
    {
      "id": "hot",
      "title": "热门精选",
      "aspect": "2:3",
      "items": [],
      "hasMore": false,
      "cursor": ""
    }
  ],
  "items": [],
  "filters": [
    {
      "key": "type",
      "label": "分类",
      "options": [{ "value": "", "label": "全部" }]
    }
  ],
  "nextCursor": "",
  "hasMore": false
}
```

### `Detail`
```json
{
  "card": {},
  "description": "剧情简介",
  "tags": ["剧情", "科幻"],
  "year": "2026",
  "area": "中国大陆",
  "actors": ["演员A"],
  "routes": [
    {
      "id": "route-0",
      "name": "主线路",
      "episodes": [
        { "index": 0, "id": "ep1", "title": "第1集", "ref": 1001, "durationSec": 2700, "url": "", "extra": {} }
      ]
    }
  ],
  "resumeRouteId": "route-0",
  "resumeEpisodeIndex": 0,
  "resumePositionSec": 0,
  "related": [],
  "canCollect": true,
  "collected": false,
  "canFollow": false,
  "followed": false
}
```

### `PlayRequest` & `PlaySession`
`POST /api/v1/play`:
```json
{
  "source": "bili",
  "id": "BV1xx411c7mD",
  "routeId": "",
  "episodeIndex": 0,
  "episodeId": "",
  "quality": "",
  "extra": {}
}
```
返回 `PlaySession`:
```json
{
  "sessionId": "sess-1",
  "source": "bili",
  "id": "BV1xx411c7mD",
  "title": "标题",
  "subtitle": "第1集",
  "author": "UP主",
  "cover": "http://127.0.0.1:43210/api/v1/image?...",
  "isLive": false,
  "isVertical": false,
  "aspectRatio": 1.7777,
  "streamUrl": "http://127.0.0.1:43211/s/xxxx/stream.m3u8",
  "streamType": "hls",
  "headers": {},
  "audioUrl": "",
  "durationSec": 620,
  "resumePositionSec": 145,
  "skipIntroSec": 0,
  "skipOutroSec": 0,
  "qualities": [{ "id": "80", "label": "1080P 高清", "active": true }],
  "routes": [{ "id": "route-0", "name": "主线路", "active": true }],
  "episodes": [],
  "currentEpisodeIndex": 0,
  "subtitles": [
    { "id": "zh-en", "label": "中英双语", "lang": "zh-Hans", "url": "http://127.0.0.1:43210/api/v1/subtitle?id=...", "format": "vtt", "bilingual": true }
  ],
  "danmaku": {
    "supported": true,
    "mode": "vod",
    "endpoint": "/api/v1/danmaku?source=bili&id=BV1xx411c7mD&ep=0",
    "wsEndpoint": ""
  },
  "actions": {
    "canLike": true,
    "liked": false,
    "canCollect": true,
    "collected": false,
    "canFollow": true,
    "followed": false,
    "likeCount": 1234,
    "commentCount": 56
  },
  "nextCard": null
}
```

## 6. 完整 HTTP / WebSocket 接口表

| 方法与路径 | 说明 |
|---|---|
| `GET /api/v1/health` | 返回 `{ok:true, version, remoteWebUrl, companionOnline}` |
| `GET /api/v1/modes` | 返回 `{modes: ModeInfo[]}`（固定 7 个，含强调色与登录状态） |
| `GET /api/v1/image?url=...&source=...` | 图片防盗链/代理透传（自动带 Referer、海外代理，红果 HEIC 可透传原始字节或降级转 JPEG） |
| `GET /api/v1/modes/{mode}/channels` | 获取该模式子频道列表 |
| `GET /api/v1/modes/{mode}/feed?channel=&cursor=&filter=` | 获取该模式书架/网格/短视频流；`filter` 为 URL 编码的 `k=v&...` |
| `GET /api/v1/modes/{mode}/detail?id=&siteKey=&extra=` | 获取剧集/视频详情、线路与选集 |
| `GET /api/v1/modes/{mode}/comments?id=&cursor=` | 获取评论列表 `{items:[{id,author,avatar,text,timeText,likeCount,replyCount}], nextCursor, hasMore}` |
| `GET /api/v1/search?q=&mode=all\|{mode}&cursor=` | 跨源或单源搜索 `{sections:[{source,label,items,error}]}` |
| `GET /api/v1/search/suggest?q=&mode=` | `{suggestions:[], hot:[], recent:[]}` |
| `DELETE /api/v1/search/recent?q=` | 删除单条或清空全部最近搜索 |
| `POST /api/v1/play` | 解析并注册本地回环流代理，返回 `PlaySession` |
| `POST /api/v1/play/progress` | 上报进度写入 `internal/hub` + 模式存储 + 异步伴侣同步 |
| `POST /api/v1/play/interact` | 点赞/收藏/关注/投币/三连 |
| `GET /api/v1/danmaku?source=&id=&ep=&seg=` | 分段弹幕 `{items:[{timeSec,text,color,mode,size}]}` |
| `GET /api/v1/subtitle?id=` | 返回标准 WebVTT / SRT 字幕文本 |
| `WS /api/v1/danmaku/ws?source=&roomId=` | 直播实时弹幕流 |
| `GET /api/v1/hub/history?limit=60` | 跨平台全局观看历史 `{items: MediaCard[]}` |
| `DELETE /api/v1/hub/history?source=&id=` | 删除历史条目 |
| `GET /api/v1/tvbox/sources` | 返回 `{subscriptions:[], disks:[], lives:[], activeSubId, tmdbKey}` |
| `POST /api/v1/tvbox/sources` | 添加订阅(`kind:"sub"`)/网盘(`kind:"disk"`)/直播(`kind:"live"`) |
| `DELETE /api/v1/tvbox/sources/{id}?kind=` | 删除片源 |
| `POST /api/v1/tvbox/sources/{id}/activate` | 切换当前生效的 TVBox 订阅源 |
| `GET /api/v1/tvbox/disk/list?sourceId=&path=` | 列出 OpenList/WebDAV 目录 `{entries:[{name,path,isDir,size,isVideo,url}]}` |
| `GET /api/v1/tvbox/live/groups` | 直播频道分组 `{groups:[{name,channels:[{id,name,logo,urls,group}]}]}` |
| `GET /api/v1/auth/status` | 返回全部 7 模式的登录状态 `{modes:{...}}` |
| `POST /api/v1/auth/{mode}/qr/start` | 启动扫码/设备码登录 `{sessionId,qrUrl,userCode,verificationUrl,expiresInSec,hint}` |
| `GET /api/v1/auth/{mode}/qr/poll?sessionId=` | 轮询扫码结果 `{status,account,message}` |
| `POST /api/v1/auth/{mode}/import` | 导入 Cookie/Session JSON |
| `POST /api/v1/auth/{mode}/logout` | 退出该模式登录 |
| `GET /api/v1/settings` / `PUT /api/v1/settings` | 读写电视端设置（主题、代理、跳过直播、连播、弹幕密度/字号/透明度/区域、字幕开关/双语/字号、OLED纯黑氛围光、片头片尾跳过、TikTok区域、默认模式） |
| `POST /api/v1/native/proxy` | Kotlin 同步 Android 系统代理 `{proxyUrl:"..."}` |
| `GET /api/v1/companion/discover` | 局域网 mDNS 发现桌面/NAS 伴侣 `{peers:[]}` |
| `POST /api/v1/companion/pair` | 输入/扫码配对 `{host,port,code}` → `{paired,peerId,peerName}` |
| `GET /api/v1/companion/status` | 当前伴侣连接与能力状态 |
| `POST /api/v1/companion/sync` | 触发配置/Session/历史同步 |
| `DELETE /api/v1/companion/pair` | 解除配对 |
| `WS /api/v1/events` | Go → TV UI 实时推送事件（见下方） |
| `WS /api/v1/native/bridge` | Go → Android 原生能力反向 RPC（`webview.eval` 等） |

### `WS /api/v1/events` 推送帧格式
```json
{ "type": "remote.search", "payload": { "query": "三体", "mode": "all" } }
```
支持事件类型：
- `remote.search`: `{query, mode}`
- `remote.open`: `{source, id, url?}`
- `remote.source_added`: `{kind, name}`
- `remote.proxy_updated`: `{proxyUrl}`
- `remote.key`: `{key: "up"|"down"|"left"|"right"|"ok"|"back"|"menu"|"play_pause"}`
- `companion.handoff`: `{card: MediaCard, positionSec, episode}`
- `companion.status`: `{paired, online, peerName}`
- `auth.updated`: `{mode, signedIn, account}`
- `toast`: `{message, level: "info"|"warn"|"error"}`

### `WS /api/v1/native/bridge` 反向 RPC 格式
Go 发送：
```json
{ "id": "req-1", "method": "webview.eval", "params": { "url": "https://www.youtube.com/robots.txt", "js": "...", "timeoutMs": 15000, "blank": true } }
```
`blank` 为 true 时 Android 不联网，用 `loadDataWithBaseURL` 在 `url` 的源上开一个空页面再执行脚本：YouTube 签名要的脚本都由内核经代理取来，而 WebView 走不到内核的代理（#142）。
Android 回复：
```json
{ "id": "req-1", "result": { "value": "...", "cookies": [] }, "error": "" }
```

## 7. 混合伴侣服务端协议（桌面版 MyDouyin 暴露）

桌面版开启「客厅伴侣服务」后：
- 监听局域网随机端口（或配置端口），通过 mDNS 注册 `_mydouyin-companion._tcp`（TXT 记录 `id`, `name`, `ver`）
- 桌面端生成 6 位数字配对码（有效期 5 分钟），电视端调 `POST /companion/v1/pair` 换取长期 `deviceToken`
- 鉴权头：`Authorization: Bearer <deviceToken>`
- 接口：
  - `GET /companion/v1/ping` → `{peerId, peerName, version, capabilities}`
  - `GET /companion/v1/export` → 导出配置、TVBox 订阅/网盘/直播源、代理配置、7 端 Session（可选字段按请求参数勾选）
  - `POST /companion/v1/history/sync` → 接收电视端 `hub.Item[]`，按 `(Source, ID)` + `WatchedAt` LWW 合并并返回合并后的最新列表
  - `POST /companion/v1/offload/yt/prepare-sabr` → 复用桌面端 `yt_web.go` 铸造 `poToken` 与解 `n-param`
  - `POST /companion/v1/offload/web/eval` → 复用桌面端 `dy.Web` 执行抖音/TikTok 签名请求
  - `POST /companion/v1/tvbox/engine/*` → 转发至桌面端已启用的 `xiugou-tv` 引擎
  - 桌面端触发 Handoff：向已连接电视的 WS 或回调端点推送 `companion.handoff` 事件
