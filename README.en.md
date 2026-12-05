# Hongguo Multi-TV Unified OpenAPI Server

<p align="center">
  <b>Pure-Go Unified OpenAPI 3.1.1 Gateway for 7 Video & Live Platforms</b><br/>
  Hongguo Short Dramas · Douyin · Bilibili · YouTube · TikTok · Renren · MyTV (TVBox / Live / WebDAV)
</p>

<p align="center">
  <a href="README.md">简体中文文档</a> ·
  <a href="https://github.com/mariotong/hongguo-multi-tv">← Companion Android TV Client</a> ·
  <a href="LICENSE">Apache-2.0 License</a>
</p>

---

## Overview

**Hongguo Multi-TV OpenAPI Server** is a zero-CGO Go backend that exposes **7 streaming platforms** behind a single authenticated **OpenAPI 3.1.1** specification (`30` HTTP + WebSocket endpoints under `/v1/*` and `/api/v1/*`), complete with server-side persistent logins, zero-buffering `HTTP 206 Range` / HLS / DASH media proxying, per-client 6-session prefetch pools, and a persistent Node.js + JSDOM YouTube `n` + `poToken` signer.

![OpenAPI Overview](docs/screenshots/01-openapi-overview.png)

## Quick Start

```bash
git clone https://github.com/mariotong/hongguo-multi-tv-openapi.git
cd hongguo-multi-tv-openapi

go test ./internal/core/... ./internal/hgopenapi/... ./cmd/openapi-server/...
./scripts/build-openapi-server.sh

MULTI_TV_API_KEY="replace-with-your-bearer-key" \
HONGGUO_API_BASE="http://127.0.0.1:18868" \
./build/openapi-server/hongguo-multi-tv-openapi-$(go env GOOS)-$(go env GOARCH) \
  --listen 127.0.0.1 --port 18871 --data-dir ./data --cache-dir ./cache
```

See [README.md](README.md) for architecture diagrams, the full 30-endpoint table, `systemd` + `Nginx` production templates, and CLI usage.

## License

Licensed under the [Apache License 2.0](LICENSE). Derivative work based on [MyDouyin](https://github.com/margbug01/MyDouyin).
