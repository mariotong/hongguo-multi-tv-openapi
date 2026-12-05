#!/usr/bin/env python3
"""CLI helper for Hongguo Multi-TV Unified OpenAPI (all 7 platforms)."""

import argparse
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request


def read_key(explicit_file: str | None) -> str:
    env_key = os.environ.get("MULTI_TV_API_KEY") or os.environ.get("HONGGUO_API_KEY")
    if env_key and env_key.strip():
        return env_key.strip()
    candidates = []
    if explicit_file:
        candidates.append(explicit_file)
    for env_path in ("MULTI_TV_API_KEY_FILE", "HONGGUO_API_KEY_FILE"):
        if os.environ.get(env_path):
            candidates.append(os.environ[env_path])
    candidates.append(os.path.expanduser("~/.config/hongguotv/tv-api-key"))
    for path in candidates:
        if path and os.path.isfile(path):
            with open(path, "r", encoding="utf-8") as f:
                val = f.read().strip()
                if val:
                    return val
    return ""


def call_api(base: str, key: str, method: str, path: str, params: dict | None = None, body: dict | None = None, auth: bool = True):
    url = base.rstrip("/") + path
    if params:
        clean = {k: str(v) for k, v in params.items() if v is not None and str(v) != ""}
        if clean:
            url += "?" + urllib.parse.urlencode(clean)
    headers = {"Accept": "application/json", "User-Agent": "HongguoMultiTV-CLI/1.0"}
    if auth:
        if not key:
            raise SystemExit("Missing API key: set MULTI_TV_API_KEY / HONGGUO_API_KEY_FILE or ~/.config/hongguotv/tv-api-key")
        headers["Authorization"] = f"Bearer {key}"
    data = None
    if body is not None:
        data = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=45) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        err_body = e.read().decode("utf-8", errors="replace")
        sys.stderr.write(f"HTTP {e.code}: {err_body}\n")
        raise SystemExit(1)


def main():
    p = argparse.ArgumentParser(description="Hongguo Multi-TV OpenAPI CLI")
    p.add_argument("--base", default=os.environ.get("MULTI_TV_OPENAPI_URL", "http://127.0.0.1:18871"))
    p.add_argument("--key-file", default=None)
    sub = p.add_subparsers(dest="cmd", required=True)

    sub.add_parser("health")
    sub.add_parser("openapi")
    sub.add_parser("modes")
    sub.add_parser("auth-status")
    sub.add_parser("settings")

    c_ch = sub.add_parser("channels")
    c_ch.add_argument("mode")

    c_feed = sub.add_parser("feed")
    c_feed.add_argument("mode")
    c_feed.add_argument("--channel", default="")
    c_feed.add_argument("--cursor", default="")

    c_det = sub.add_parser("detail")
    c_det.add_argument("mode")
    c_det.add_argument("id")

    c_cm = sub.add_parser("comments")
    c_cm.add_argument("mode")
    c_cm.add_argument("id")
    c_cm.add_argument("--cursor", default="")

    c_sr = sub.add_parser("search")
    c_sr.add_argument("q")
    c_sr.add_argument("--mode", default="all")

    c_pl = sub.add_parser("play")
    c_pl.add_argument("mode")
    c_pl.add_argument("id")
    c_pl.add_argument("--ep", type=int, default=0)
    c_pl.add_argument("--quality", default="")

    args = p.parse_args()
    key = read_key(args.key_file)

    if args.cmd == "health":
        res = call_api(args.base, key, "GET", "/health", auth=False)
    elif args.cmd == "openapi":
        res = call_api(args.base, key, "GET", "/openapi.json")
    elif args.cmd == "modes":
        res = call_api(args.base, key, "GET", "/v1/modes")
    elif args.cmd == "auth-status":
        res = call_api(args.base, key, "GET", "/v1/auth/status")
    elif args.cmd == "settings":
        res = call_api(args.base, key, "GET", "/v1/settings")
    elif args.cmd == "channels":
        res = call_api(args.base, key, "GET", f"/v1/modes/{args.mode}/channels")
    elif args.cmd == "feed":
        res = call_api(args.base, key, "GET", f"/v1/modes/{args.mode}/feed", {"channel": args.channel, "cursor": args.cursor})
    elif args.cmd == "detail":
        res = call_api(args.base, key, "GET", f"/v1/modes/{args.mode}/detail", {"id": args.id})
    elif args.cmd == "comments":
        res = call_api(args.base, key, "GET", f"/v1/modes/{args.mode}/comments", {"id": args.id, "cursor": args.cursor})
    elif args.cmd == "search":
        res = call_api(args.base, key, "GET", "/v1/search", {"q": args.q, "mode": args.mode})
    elif args.cmd == "play":
        res = call_api(args.base, key, "POST", "/v1/play", body={"source": args.mode, "id": args.id, "episodeIndex": args.ep, "quality": args.quality})
    else:
        raise SystemExit(2)

    print(json.dumps(res, ensure_ascii=False, indent=2))


if __name__ == "__main__":
    main()
