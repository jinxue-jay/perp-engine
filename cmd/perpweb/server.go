package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"time"

	"github.com/jinxue-jay/perp-engine/sim"
)

//go:embed static
var static embed.FS

// handler 是 HTTP 处理函数。它们只读 sim.Live 发布的快照（Frame），注入场景也是把请求交给模拟 goroutine，
// 自己从不碰引擎（见 sim/live.go 的并发模型）。
type handler struct {
	live *sim.Live
	done <-chan struct{} // 服务器要关闭了：SSE 连接据此结束
}

// newHandler 返回网页服务的全部路由。
func newHandler(live *sim.Live, done <-chan struct{}) http.Handler {
	h := &handler{live: live, done: done}
	mux := http.NewServeMux()
	mux.Handle("GET /", staticHandler())
	mux.HandleFunc("GET /api/state", h.state)
	mux.HandleFunc("GET /api/stream", h.stream)
	mux.HandleFunc("POST /api/scenario/{name}", h.scenario)
	mux.HandleFunc("POST /api/control/{op}", h.control)
	return mux
}

// staticHandler 提供网页文件：/ 是 index.html，其余路径对应 static 目录下的文件，找不到时 404。
// 和 mini-exchange/web 的做法一样。
func staticHandler() http.Handler {
	sub, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // 只有 go:embed 的目录名写错才会发生，测试一跑就能发现
	}
	files := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache") // 改了网页、重新编译以后，浏览器刷新就能看到
		w.Header().Set("X-Content-Type-Options", "nosniff")
		files.ServeHTTP(w, r)
	})
}

// state 返回最新一帧的 JSON。每一帧在发布时就编码好了，这里直接写出去。
func (h *handler) state(w http.ResponseWriter, r *http.Request) {
	f := h.live.Latest()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(f.JSON)
}

// pingEvery：没有新的一帧（比如暂停了）时多久发一次注释行，免得连接被中间的代理当成空闲断开。
const pingEvery = 15 * time.Second

// stream 是 Server-Sent Events：连上先推一次当前状态，之后每发布一帧推一次（每一帧都是完整状态，
// 客户端慢了就跳过中间的帧）。浏览器的 EventSource 断线以后按 retry 自动重连，重连上又先拿到完整状态。
func (h *handler) stream(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no") // 让 nginx 之类的代理不要缓冲
	if _, err := io.WriteString(w, "retry: 1000\n\n"); err != nil {
		return
	}
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	f, send := h.live.Latest(), true
	for {
		if send {
			// JSON 里没有换行（字符串里的换行会转义成 \n），整帧放在一行 data: 里
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", f.Version, f.JSON); err != nil {
				return
			}
		}
		if err := rc.Flush(); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-h.done:
			return
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			send = false
		case <-f.Next():
			f, send = h.live.Latest(), true
		}
	}
}

// scenario 注入场景。不认识的场景 404；模拟已经停下（只能重置）409；幅度不合法 400。
func (h *handler) scenario(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !sim.IsScenario(name) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": fmt.Sprintf("不认识的场景 %q", name), "scenarios": sim.Scenarios})
		return
	}
	percent := 0
	if v := r.URL.Query().Get("percent"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf("percent 要是整数：%q", v)})
			return
		}
		percent = p
	}
	if !h.do(w, r, name, percent) {
		return
	}
	for _, sc := range sim.Scenarios {
		if sc.Name == name {
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "scenario": sc})
		}
	}
}

// control 暂停、继续、单步。
func (h *handler) control(w http.ResponseWriter, r *http.Request) {
	op := r.PathValue("op")
	if !sim.IsControl(op) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": fmt.Sprintf("不认识的操作 %q，可以是 pause、resume、step", op)})
		return
	}
	if h.do(w, r, op, 0) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "op": op})
	}
}

// do 把操作交给模拟 goroutine 执行，最多等 5 秒。出错时写好错误响应，返回 false。
func (h *handler) do(w http.ResponseWriter, r *http.Request, op string, percent int) bool {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	err := h.live.Do(ctx, op, percent)
	switch {
	case err == nil:
		return true
	case errors.Is(err, sim.ErrBadPercent):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "模拟没有响应：" + err.Error()})
	default:
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()}) // 比如模拟已经停下只能重置、没暂停就单步
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
