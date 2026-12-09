package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/sim"
)

// newTestServer 起一个真的 HTTP 服务（httptest），后面跑着每 every 走一步的模拟。测试结束时全部停掉。
func newTestServer(t *testing.T, every time.Duration) (*httptest.Server, *sim.Live) {
	t.Helper()
	live := sim.NewLive(sim.Config{Seed: 1}, every)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		live.Run(ctx)
		close(done)
	}()
	srv := httptest.NewServer(newHandler(live, ctx.Done()))
	t.Cleanup(func() {
		cancel() // SSE 连接盯着它，先结束，srv.Close 才不会干等
		srv.Close()
		<-done
	})
	return srv, live
}

func do(t *testing.T, method, url string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(body)
}

func getState(t *testing.T, srv *httptest.Server) sim.State {
	t.Helper()
	res, body := do(t, http.MethodGet, srv.URL+"/api/state")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/state：HTTP %d", res.StatusCode)
	}
	var st sim.State
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatalf("/api/state 不是合法的 JSON：%v", err)
	}
	return st
}

// waitState 每 10 毫秒拉一次 /api/state，直到满足 cond，最多等 5 秒。
func waitState(t *testing.T, srv *httptest.Server, what string, cond func(sim.State) bool) sim.State {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := getState(t, srv)
		if cond(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("等了 5 秒还没等到：%s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------- 网页 ----------

func TestServesPageAndAssets(t *testing.T) {
	srv, _ := newTestServer(t, time.Hour)
	for _, c := range []struct{ path, contentType, contains string }{
		{"/", "text/html", "<title>永续合约看盘</title>"},
		{"/app.js", "javascript", "new EventSource('/api/stream')"},
		{"/style.css", "text/css", "--up"},
	} {
		res, body := do(t, http.MethodGet, srv.URL+c.path)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s：HTTP %d", c.path, res.StatusCode)
		}
		if ct := res.Header.Get("Content-Type"); !strings.Contains(ct, c.contentType) {
			t.Errorf("%s：Content-Type 是 %q，应该包含 %q", c.path, ct, c.contentType)
		}
		if !strings.Contains(body, c.contains) {
			t.Errorf("%s：内容里应该有 %q", c.path, c.contains)
		}
		if res.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s：应该带 Cache-Control: no-cache", c.path)
		}
	}
	if res, _ := do(t, http.MethodGet, srv.URL+"/no-such-file.js"); res.StatusCode != http.StatusNotFound {
		t.Errorf("不存在的文件应该 404，实际 %d", res.StatusCode)
	}
}

// 网页里引用的每个文件都要真的存在：改了文件名忘了改引用，页面会悄悄坏掉。
func TestPageReferencesExistingFiles(t *testing.T) {
	srv, _ := newTestServer(t, time.Hour)
	_, page := do(t, http.MethodGet, srv.URL+"/")
	refs := regexp.MustCompile(`(?:src|href)="([^"]+)"`).FindAllStringSubmatch(page, -1)
	if len(refs) < 2 {
		t.Fatalf("index.html 里应该至少引用 style.css 和 app.js：%v", refs)
	}
	for _, m := range refs {
		if strings.Contains(m[1], "://") {
			t.Errorf("网页不应该引用外部资源（不用 CDN）：%s", m[1])
			continue
		}
		if res, _ := do(t, http.MethodGet, srv.URL+"/"+m[1]); res.StatusCode != http.StatusOK {
			t.Errorf("index.html 引用的 %s：HTTP %d", m[1], res.StatusCode)
		}
	}
	// 场景按钮和后端的场景一一对应
	for _, sc := range sim.Scenarios {
		if !strings.Contains(page, `data-op="`+sc.Name+`"`) {
			t.Errorf("网页上没有场景 %s 的按钮", sc.Name)
		}
	}
}

// ---------- 状态接口 ----------

func TestStateIsValidJSON(t *testing.T) {
	srv, _ := newTestServer(t, time.Hour)
	res, _ := do(t, http.MethodGet, srv.URL+"/api/state")
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type 应该是 JSON：%q", ct)
	}
	st := getState(t, srv)
	switch {
	case st.Symbol != engine.BTCUSDT || st.PriceDecimals != 1 || st.QtyDecimals != 3:
		t.Errorf("交易对参数不对：%s %d %d", st.Symbol, st.PriceDecimals, st.QtyDecimals)
	case st.Prices.Mark <= 0 || st.Prices.Index <= 0:
		t.Errorf("第 0 步就应该有指数和标记价格：%+v", st.Prices)
	case len(st.Traders) != 10 || len(st.Book.Bids) == 0 || len(st.Book.Asks) == 0:
		t.Errorf("应该有 10 个交易员、两边都有盘口：%d %d %d", len(st.Traders), len(st.Book.Bids), len(st.Book.Asks))
	case !st.Recon.Conserved || st.Recon.Long != st.Recon.Short || !st.Recon.Invariants:
		t.Errorf("对账应该全部通过：%+v", st.Recon)
	case st.Insurance != sim.InitialInsurance || len(st.Events) == 0:
		t.Errorf("保险基金应该是初始注资，事件流里有\"模拟开始\"：%d %d", st.Insurance, len(st.Events))
	}
}

// ---------- 场景 ----------

// post 发一个 POST，要求 HTTP 200。
func post(t *testing.T, srv *httptest.Server, path string) {
	t.Helper()
	if res, body := do(t, http.MethodPost, srv.URL+path); res.StatusCode != http.StatusOK {
		t.Fatalf("POST %s：HTTP %d %s", path, res.StatusCode, body)
	}
}

// 暴跌：接口返回的时候，最新状态里已经有这条场景事件；接着走下去，出现强平、保险基金赔付和 ADL。
// 模拟的时钟设成一小时一步（等于不自己走），用暂停 + 单步一步一步推：结果是确定的，和 sim 包的测试一样。
func TestScenarioCrash(t *testing.T) {
	srv, _ := newTestServer(t, time.Hour)
	post(t, srv, "/api/control/pause")
	for range 120 {
		post(t, srv, "/api/control/step")
	}
	post(t, srv, "/api/scenario/crash")
	st := getState(t, srv)
	if st.Steps != 120 || !slices.ContainsFunc(st.Events, func(e sim.Event) bool { return strings.HasPrefix(e.Text, "场景：暴跌") }) {
		t.Fatalf("接口返回的时候，状态里就应该有暴跌这条事件（第 %d 步）", st.Steps)
	}
	for range 12 {
		post(t, srv, "/api/control/step")
	}
	var liq, payout, adl bool
	for _, e := range getState(t, srv).Events {
		liq = liq || e.Kind == sim.KindLiquidation
		payout = payout || slices.Contains(e.Tags, "保险基金赔付")
		adl = adl || slices.Contains(e.Tags, "ADL")
	}
	if !liq || !payout || !adl {
		t.Errorf("暴跌之后应该有强平 %v、保险基金赔付 %v、ADL %v", liq, payout, adl)
	}
}

func TestScenarioErrors(t *testing.T) {
	srv, _ := newTestServer(t, time.Hour)
	for _, c := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPost, "/api/scenario/nope", http.StatusNotFound},                // 不认识的场景
		{http.MethodPost, "/api/scenario/crash?percent=abc", http.StatusBadRequest}, // 幅度不是整数
		{http.MethodPost, "/api/scenario/crash?percent=99", http.StatusBadRequest},  // 幅度太大
		{http.MethodPost, "/api/control/explode", http.StatusNotFound},              // 不认识的控制命令
		{http.MethodPost, "/api/control/step", http.StatusConflict},                 // 没暂停不能单步
		{http.MethodGet, "/api/scenario/crash", http.StatusNotFound},                // 场景只能 POST
	} {
		res, body := do(t, c.method, srv.URL+c.path)
		if res.StatusCode != c.status {
			t.Errorf("%s %s：应该 HTTP %d，实际 %d %s", c.method, c.path, c.status, res.StatusCode, body)
		}
		if c.status != http.StatusNotFound || c.method == http.MethodPost {
			if !json.Valid([]byte(body)) || !strings.Contains(body, `"error"`) {
				t.Errorf("%s %s：错误也应该是 JSON：%s", c.method, c.path, body)
			}
		}
	}
	if st := getState(t, srv); len(st.Events) != 1 {
		t.Errorf("被拒绝的请求不应该改变模拟：%d 条事件", len(st.Events))
	}
}

func TestControlPauseStepResume(t *testing.T) {
	srv, _ := newTestServer(t, 2*time.Millisecond)
	if res, body := do(t, http.MethodPost, srv.URL+"/api/control/pause"); res.StatusCode != http.StatusOK {
		t.Fatalf("pause：%d %s", res.StatusCode, body)
	}
	st := getState(t, srv)
	if !st.Paused {
		t.Fatal("暂停以后状态里 paused 应该是 true")
	}
	time.Sleep(20 * time.Millisecond)
	if again := getState(t, srv); again.Steps != st.Steps {
		t.Fatalf("暂停的时候不应该往前走：%d → %d", st.Steps, again.Steps)
	}
	if res, body := do(t, http.MethodPost, srv.URL+"/api/control/step"); res.StatusCode != http.StatusOK {
		t.Fatalf("step：%d %s", res.StatusCode, body)
	}
	if after := getState(t, srv); after.Steps != st.Steps+1 {
		t.Fatalf("单步应该正好走一步：%d → %d", st.Steps, after.Steps)
	}
	if res, _ := do(t, http.MethodPost, srv.URL+"/api/control/resume"); res.StatusCode != http.StatusOK {
		t.Fatal("resume 失败")
	}
	waitState(t, srv, "继续以后接着走", func(s sim.State) bool { return !s.Paused && s.Steps > st.Steps+3 })
}

// ---------- 实时推送 ----------

// SSE：连上马上收到 retry 和当前状态（第一帧）；之后每发布一帧（每走一步、每次操作）收到一帧，id 递增，
// data 是合法的状态 JSON。模拟设成一小时一步（不自己走），每一帧都由测试触发：
// 哪一帧没有 Flush 出去，客户端就一直收不到，测试超时失败。
func TestStreamSendsFrames(t *testing.T) {
	srv, _ := newTestServer(t, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type 应该是 text/event-stream：%q", ct)
	}
	r := bufio.NewReaderSize(res.Body, 1<<20)
	var lastID uint64
	sawRetry := false
	// next 读到下一帧为止，返回它的 id 和状态
	next := func(what string) sim.State {
		t.Helper()
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("等%s的时候出错：%v", what, err)
			}
			line = strings.TrimSuffix(line, "\n")
			switch {
			case line == "retry: 1000":
				sawRetry = true
			case strings.HasPrefix(line, "id: "):
				id, err := strconv.ParseUint(strings.TrimPrefix(line, "id: "), 10, 64)
				if err != nil || id <= lastID {
					t.Errorf("id 应该是递增的整数：%d → %q", lastID, line)
				}
				lastID = id
			case strings.HasPrefix(line, "data: "):
				var st sim.State
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &st); err != nil {
					t.Fatalf("%s的 data 不是合法的状态 JSON：%v", what, err)
				}
				return st
			}
		}
	}
	if st := next("第一帧"); st.Symbol != engine.BTCUSDT || st.Steps != 0 || !sawRetry || lastID == 0 {
		t.Fatalf("连上应该先收到 retry 和第 0 步的状态：retry %v，id %d，第 %d 步", sawRetry, lastID, st.Steps)
	}
	post(t, srv, "/api/control/pause")
	if st := next("暂停以后的那一帧"); !st.Paused {
		t.Error("暂停以后推过来的状态应该是 paused")
	}
	post(t, srv, "/api/control/step")
	if st := next("单步以后的那一帧"); st.Steps != 1 {
		t.Errorf("单步以后推过来的状态应该是第 1 步，实际第 %d 步", st.Steps)
	}
}

// ---------- 启动 ----------

// run 打印"永续合约看盘：http://地址/"，这个地址能打开；ctx 结束（Ctrl-C）以后正常退出，SSE 连接也跟着结束。
func TestRunPrintsAddressAndShutsDown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := run(ctx, pw, "127.0.0.1:0", 5*time.Millisecond, 1)
		pw.Close()
		errc <- err
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^永续合约看盘：(http://127\.0\.0\.1:\d+/)\n$`).FindStringSubmatch(line)
	if m == nil {
		t.Fatalf("启动时应该打印网页地址，实际是 %q", line)
	}
	go io.Copy(io.Discard, pr)
	if res, body := do(t, http.MethodGet, m[1]); res.StatusCode != http.StatusOK || !strings.Contains(body, "永续合约看盘") {
		t.Fatalf("打开 %s：HTTP %d", m[1], res.StatusCode)
	}
	// 开一个 SSE 连接挂着：关服务器的时候它也要能结束
	stream, err := http.Get(m[1] + "api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Ctrl-C 以后应该正常退出：%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ctrl-C 以后 5 秒还没退出")
	}
	if err := run(context.Background(), io.Discard, "127.0.0.1:0", 0, 1); err == nil {
		t.Error("-speed 0 应该报错")
	}
}
