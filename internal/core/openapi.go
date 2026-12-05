package core

import (
	"net/http"
	"strings"
)

// openAPISpec returns the OpenAPI 3.1.1 document covering all 7 platforms
// (Hongguo via upstream Hongguo OpenAPI + Douyin, Bilibili, YouTube, TikTok,
// Renren, MyTV/TVBox) and media/danmaku/subtitle/auth/settings endpoints.
func (c *Core) openAPISpec(r *http.Request) (any, error) {
	baseURL := c.requestPublicBase(r)
	hgBase, _ := c.env.settings.EffectiveHongguo()
	enabled := c.enabledModes()
	modeEnum := make([]string, 0, len(enabled))
	for _, m := range enabled {
		modeEnum = append(modeEnum, string(m))
	}

	modeParam := map[string]any{
		"name":        "mode",
		"in":          "path",
		"required":    true,
		"description": "平台模式（当前 OpenAPI 覆盖模式：" + strings.Join(modeEnum, ", ") + "；未覆盖平台由客户端直连）",
		"schema":      map[string]any{"type": "string", "enum": modeEnum},
	}

	jsonOK := func(desc string) map[string]any {
		return map[string]any{
			"200": map[string]any{
				"description": desc,
				"content":     map[string]any{"application/json": map[string]any{"schema": map[string]any{"type": "object"}}},
			},
			"401": map[string]any{"description": "Bearer API Key 缺失或无效"},
		}
	}

	return map[string]any{
		"openapi": "3.1.1",
		"info": map[string]any{
			"title":       "Hongguo Multi-TV OpenAPI",
			"version":     "1.0.0",
			"description": "多平台电视与聚合 OpenAPI：红果短剧/漫剧直连自建红果 OpenAPI（" + hgBase + "），抖音 / B站 / 人人视频 / MyTV 走无状态 OpenAPI（服务端不保存共享用户登录态，每个客户端通过 X-Client-Id 与 X-Client-Auth / X-Mode-Auth 透传自身登录凭证）；YouTube 与 TikTok 不经由 OpenAPI 覆盖，由客户端本机直连。",
		},
		"servers":  []map[string]any{{"url": baseURL}},
		"security": []map[string]any{{"BearerAuth": []string{}}},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"BearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "API Key",
					"description":  "使用与红果 OpenAPI 一致的 Bearer API Key（支持复用 keys.json 或配置静态 Key）",
				},
			},
		},
		"paths": map[string]any{
			"/health": map[string]any{
				"get": map[string]any{
					"summary":  "服务健康检查",
					"security": []any{},
					"responses": map[string]any{
						"200": map[string]any{"description": "服务正常运行"},
					},
				},
			},
			"/openapi.json": map[string]any{
				"get": map[string]any{
					"summary":   "读取完整 OpenAPI 3.1.1 接口文档",
					"responses": jsonOK("OpenAPI 规范 JSON"),
				},
			},
			"/v1/modes": map[string]any{
				"get": map[string]any{
					"summary":   "列出全部 7 个平台模式及登录/代理状态",
					"responses": jsonOK("模式列表"),
				},
			},
			"/v1/logs": map[string]any{
				"post": map[string]any{
					"summary":   "客户端上传日志批次：{device, entries[]}，按天和客户端（X-Client-Id）存 JSONL，保留 7 天、总量上限 512MB",
					"responses": jsonOK("已存条数"),
				},
				"get": map[string]any{
					"summary": "读取客户端日志：不带 client 列出当天有日志的客户端，带 client 返回最后 tail 行（默认 500，最多 5000）",
					"parameters": []any{
						map[string]any{"name": "date", "in": "query", "description": "YYYY-MM-DD，默认今天", "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "client", "in": "query", "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "tail", "in": "query", "schema": map[string]any{"type": "integer"}},
					},
					"responses": jsonOK("日志行"),
				},
			},
			"/v1/modes/{mode}/channels": map[string]any{
				"get": map[string]any{
					"summary":    "获取指定平台的频道/Tab 列表（红果：登录推荐/推荐/短剧/漫剧/榜单/账号收藏/账号点赞/观看历史；抖音：推荐/精选/关注/直播/历史）",
					"parameters": []any{modeParam},
					"responses":  jsonOK("频道列表"),
				},
			},
			"/v1/modes/{mode}/feed": map[string]any{
				"get": map[string]any{
					"summary": "拉取指定平台频道的内容流/列表/货架",
					"parameters": []any{
						modeParam,
						map[string]any{"name": "channel", "in": "query", "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "cursor", "in": "query", "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "filter", "in": "query", "description": "URL 编码的筛选 key=value，可选值见返回的 filters：红果榜单 board=hot-drama，抖音精选 tag=300215", "schema": map[string]any{"type": "string"}},
					},
					"responses": jsonOK("内容流分页"),
				},
			},
			"/v1/modes/{mode}/detail": map[string]any{
				"get": map[string]any{
					"summary": "获取剧集/视频详情、选集、互动量与续播位置",
					"parameters": []any{
						modeParam,
						map[string]any{"name": "id", "in": "query", "required": true, "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "siteKey", "in": "query", "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "extra", "in": "query", "schema": map[string]any{"type": "string"}},
					},
					"responses": jsonOK("详情对象"),
				},
			},
			"/v1/modes/{mode}/comments": map[string]any{
				"get": map[string]any{
					"summary": "分页读取视频/分集评论（红果 id 支持 seriesId 或 seriesId:videoId）",
					"parameters": []any{
						modeParam,
						map[string]any{"name": "id", "in": "query", "required": true, "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "cursor", "in": "query", "schema": map[string]any{"type": "string"}},
					},
					"responses": jsonOK("评论分页"),
				},
			},
			"/v1/search": map[string]any{
				"get": map[string]any{
					"summary": "单平台或全 7 平台并发聚合搜索",
					"parameters": []any{
						map[string]any{"name": "q", "in": "query", "required": true, "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "mode", "in": "query", "schema": map[string]any{"type": "string", "default": "all"}},
						map[string]any{"name": "cursor", "in": "query", "schema": map[string]any{"type": "string"}},
					},
					"responses": jsonOK("按平台分组的搜索结果"),
				},
			},
			"/v1/search/suggest": map[string]any{
				"get": map[string]any{
					"summary": "搜索联想、热搜与最近搜索词",
					"parameters": []any{
						map[string]any{"name": "q", "in": "query", "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "mode", "in": "query", "schema": map[string]any{"type": "string"}},
					},
					"responses": jsonOK("搜索建议"),
				},
			},
			"/v1/search/recent": map[string]any{
				"delete": map[string]any{
					"summary": "清除单条或全部最近搜索记录",
					"parameters": []any{
						map[string]any{"name": "q", "in": "query", "schema": map[string]any{"type": "string"}},
					},
					"responses": jsonOK("删除结果"),
				},
			},
			"/v1/play": map[string]any{
				"post": map[string]any{
					"summary": "解析播放会话并返回同源可播流地址（支持 HLS/DASH/MP4、清晰度、弹幕与字幕）",
					"requestBody": map[string]any{
						"required": true,
						"content": map[string]any{
							"application/json": map[string]any{
								"schema": map[string]any{
									"type":     "object",
									"required": []string{"source", "id"},
									"properties": map[string]any{
										"source":       map[string]any{"type": "string", "enum": modeEnum},
										"id":           map[string]any{"type": "string"},
										"routeId":      map[string]any{"type": "string"},
										"episodeIndex": map[string]any{"type": "integer"},
										"episodeId":    map[string]any{"type": "string"},
										"quality":      map[string]any{"type": "string"},
									},
								},
							},
						},
					},
					"responses": jsonOK("播放会话 PlaySession"),
				},
			},
			"/v1/media/{path}": map[string]any{
				"get": map[string]any{
					"summary": "同源媒体流代理（支持 HTTP Range、自动改写 HLS 播放列表 URL）",
					"parameters": []any{
						map[string]any{"name": "path", "in": "path", "required": true, "schema": map[string]any{"type": "string"}},
					},
					"responses": map[string]any{
						"200": map[string]any{"description": "媒体流 / M3U8"},
						"206": map[string]any{"description": "Range 分段媒体流"},
					},
				},
			},
			"/v1/play/progress": map[string]any{
				"post": map[string]any{
					"summary":   "上报观看进度并写入跨平台观看历史",
					"responses": jsonOK("上报结果"),
				},
			},
			"/v1/play/interact": map[string]any{
				"post": map[string]any{
					"summary":   "视频互动（红果 collect 会调用上游 PUT /v1/account/favorites/{seriesId} 写回账号收藏）",
					"responses": jsonOK("互动后状态"),
				},
			},
			"/v1/danmaku": map[string]any{
				"get": map[string]any{
					"summary": "按时间段获取点播弹幕",
					"parameters": []any{
						map[string]any{"name": "source", "in": "query", "required": true, "schema": map[string]any{"type": "string", "enum": modeEnum}},
						map[string]any{"name": "id", "in": "query", "required": true, "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "ep", "in": "query", "schema": map[string]any{"type": "integer"}},
						map[string]any{"name": "seg", "in": "query", "schema": map[string]any{"type": "integer"}},
					},
					"responses": jsonOK("弹幕列表"),
				},
			},
			"/v1/danmaku/ws": map[string]any{
				"get": map[string]any{
					"summary":   "直播实时弹幕 WebSocket",
					"responses": map[string]any{"101": map[string]any{"description": "WebSocket 升级"}},
				},
			},
			"/v1/subtitle": map[string]any{
				"get": map[string]any{
					"summary": "读取注册的 WebVTT/SRT 字幕（支持双语字幕）",
					"parameters": []any{
						map[string]any{"name": "id", "in": "query", "required": true, "schema": map[string]any{"type": "string"}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "字幕正文"}},
				},
			},
			"/v1/image": map[string]any{
				"get": map[string]any{
					"summary": "封面图代理（自动处理防盗链 Referer、海外代理与 HEIC）",
					"parameters": []any{
						map[string]any{"name": "url", "in": "query", "required": true, "schema": map[string]any{"type": "string"}},
						map[string]any{"name": "source", "in": "query", "schema": map[string]any{"type": "string", "enum": modeEnum}},
					},
					"responses": map[string]any{"200": map[string]any{"description": "图片字节"}},
				},
			},
			"/v1/hub/history": map[string]any{
				"get": map[string]any{
					"summary":   "获取全七端合并的继续观看历史",
					"responses": jsonOK("历史列表"),
				},
				"delete": map[string]any{
					"summary":   "删除单条、单平台或全部观看历史",
					"responses": jsonOK("删除结果"),
				},
			},
			"/v1/tvbox/sources": map[string]any{
				"get":  map[string]any{"summary": "列出 MyTV 订阅源、直播源与网盘", "responses": jsonOK("片源列表")},
				"post": map[string]any{"summary": "添加 MyTV 订阅源/直播源/网盘/TMDB Key", "responses": jsonOK("添加结果")},
			},
			"/v1/tvbox/sources/{id}": map[string]any{
				"delete": map[string]any{"summary": "删除指定 MyTV 片源", "responses": jsonOK("删除结果")},
			},
			"/v1/tvbox/sources/{id}/activate": map[string]any{
				"post": map[string]any{"summary": "切换当前激活的 TVBox 订阅源", "responses": jsonOK("切换结果")},
			},
			"/v1/tvbox/disk/list": map[string]any{
				"get": map[string]any{"summary": "浏览网盘目录（OpenList/WebDAV）", "responses": jsonOK("目录项")},
			},
			"/v1/tvbox/live/groups": map[string]any{
				"get": map[string]any{"summary": "获取直播频道分组", "responses": jsonOK("直播分组")},
			},
			"/v1/auth/status": map[string]any{
				"get": map[string]any{"summary": "查询全部平台账号登录状态（红果反映服务端共享账号状态）", "responses": jsonOK("登录状态")},
			},
			"/v1/auth/{mode}/qr/start": map[string]any{
				"post": map[string]any{"summary": "发起平台扫码登录", "parameters": []any{modeParam}, "responses": jsonOK("二维码会话")},
			},
			"/v1/auth/{mode}/qr/poll": map[string]any{
				"get": map[string]any{"summary": "轮询扫码登录状态", "parameters": []any{modeParam}, "responses": jsonOK("轮询结果")},
			},
			"/v1/auth/{mode}/import": map[string]any{
				"post": map[string]any{"summary": "导入 Cookie 或红果 OpenAPI Key 配置", "parameters": []any{modeParam}, "responses": jsonOK("导入后状态")},
			},
			"/v1/auth/{mode}/logout": map[string]any{
				"post": map[string]any{"summary": "退出指定平台账号", "parameters": []any{modeParam}, "responses": jsonOK("退出结果")},
			},
			"/v1/settings": map[string]any{
				"get": map[string]any{"summary": "读取设置（含红果 OpenAPI 地址与配置状态，不回显密钥）", "responses": jsonOK("当前设置")},
				"put": map[string]any{"summary": "更新设置（支持动态修改代理、红果 OpenAPI 地址/Key、播放与弹幕参数）", "responses": jsonOK("更新后设置")},
			},
		},
	}, nil
}
