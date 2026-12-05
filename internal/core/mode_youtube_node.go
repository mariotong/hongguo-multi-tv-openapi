package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// ytNodeRunner runs YouTube's base.js n-solver and BotGuard WebPO minter in a
// persistent Node.js + JSDOM subprocess on the OpenAPI server, eliminating any
// dependency on the TV's WebView or reverse bridge for YouTube playback.
type ytNodeRunner struct {
	nodeBin    string
	scriptPath string

	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	seq    atomic.Int64
}

type ytNodeReq struct {
	ID int64  `json:"id"`
	JS string `json:"js"`
}

type ytNodeResp struct {
	ID    int64           `json:"id"`
	Value json.RawMessage `json:"value"`
	Error string          `json:"error"`
}

// discoverYTNodeRunner finds a local Node.js + JSDOM worker if present on the
// host (e.g. /opt/hongguo-multi-tv-openapi/yt-signer/{node,worker.js} on OCI).
// Returns nil when unavailable (for example on Android TV local cores).
func discoverYTNodeRunner() *ytNodeRunner {
	scriptPath := strings.TrimSpace(os.Getenv("MULTI_TV_YT_SIGNER_SCRIPT"))
	if scriptPath == "" {
		var candidates []string
		if exe, err := os.Executable(); err == nil {
			exeDir := filepath.Dir(exe)
			candidates = append(candidates, filepath.Join(exeDir, "yt-signer", "worker.js"))
		}
		candidates = append(candidates, filepath.Join("scripts", "yt-signer", "worker.js"))
		for _, c := range candidates {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				// Require jsdom next to the worker (or in NODE_PATH) so we never
				// claim availability on hosts without jsdom installed.
				if _, jerr := os.Stat(filepath.Join(filepath.Dir(c), "node_modules", "jsdom")); jerr == nil {
					scriptPath = c
					break
				}
			}
		}
	}
	if scriptPath == "" {
		return nil
	}
	if st, err := os.Stat(scriptPath); err != nil || st.IsDir() {
		return nil
	}

	nodeBin := strings.TrimSpace(os.Getenv("MULTI_TV_YT_SIGNER_NODE"))
	if nodeBin == "" {
		localNode := filepath.Join(filepath.Dir(scriptPath), "node")
		if st, err := os.Stat(localNode); err == nil && !st.IsDir() {
			nodeBin = localNode
		} else if p, err := exec.LookPath("node"); err == nil {
			nodeBin = p
		}
	}
	if nodeBin == "" {
		return nil
	}
	return &ytNodeRunner{nodeBin: nodeBin, scriptPath: scriptPath}
}

func (r *ytNodeRunner) ensureStartedLocked() error {
	if r.cmd != nil && r.cmd.Process != nil && r.stdin != nil && r.reader != nil {
		return nil
	}
	r.stopLocked()
	cmd := exec.Command(r.nodeBin, r.scriptPath)
	cmd.Dir = filepath.Dir(r.scriptPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	r.cmd = cmd
	r.stdin = stdin
	r.reader = bufio.NewReaderSize(stdout, 1<<20)
	return nil
}

func (r *ytNodeRunner) stopLocked() {
	if r.stdin != nil {
		_ = r.stdin.Close()
		r.stdin = nil
	}
	if r.cmd != nil {
		if r.cmd.Process != nil {
			_ = r.cmd.Process.Kill()
		}
		_ = r.cmd.Wait()
		r.cmd = nil
	}
	r.reader = nil
}

func (r *ytNodeRunner) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.stopLocked()
	r.mu.Unlock()
}

func (r *ytNodeRunner) Eval(ctx context.Context, js string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.ensureStartedLocked(); err != nil {
		return nil, fmt.Errorf("启动服务端 YouTube 签名器失败：%w", err)
	}
	id := r.seq.Add(1)
	payload, err := json.Marshal(ytNodeReq{ID: id, JS: js})
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')

	if _, err := r.stdin.Write(payload); err != nil {
		r.stopLocked()
		// Retry once on a fresh worker in case the previous process exited.
		if serr := r.ensureStartedLocked(); serr != nil {
			return nil, fmt.Errorf("重启服务端 YouTube 签名器失败：%w", serr)
		}
		if _, werr := r.stdin.Write(payload); werr != nil {
			r.stopLocked()
			return nil, werr
		}
	}

	type readRes struct {
		line []byte
		err  error
	}
	ch := make(chan readRes, 1)
	reader := r.reader
	go func() {
		line, rerr := reader.ReadBytes('\n')
		ch <- readRes{line: line, err: rerr}
	}()

	select {
	case <-ctx.Done():
		// Kill stuck worker so the next call gets a clean process.
		r.stopLocked()
		return nil, ctx.Err()
	case res := <-ch:
		if res.err != nil {
			r.stopLocked()
			return nil, fmt.Errorf("服务端 YouTube 签名器异常退出：%w", res.err)
		}
		var resp ytNodeResp
		if err := json.Unmarshal(res.line, &resp); err != nil {
			r.stopLocked()
			return nil, fmt.Errorf("解析服务端签名回复失败：%w", err)
		}
		if resp.Error != "" {
			return nil, errors.New(resp.Error)
		}
		return unquoteJSON(resp.Value), nil
	}
}
