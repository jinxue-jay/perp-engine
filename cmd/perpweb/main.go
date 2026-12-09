// perpweb 是永续合约的实时看盘网页：一个进程里跑引擎、价格服务、模拟行情源和一群模拟账户（sim 包），
// 用加速的模拟时钟往前走；同时开一个 HTTP 服务，提供网页、状态接口、实时推送和"制造事件"的按钮。
//
//	go run ./cmd/perpweb                          # 打开 http://127.0.0.1:18090/
//	go run ./cmd/perpweb -speed 500ms -seed 7     # 慢一点（每个模拟分钟 0.5 秒），换一个随机种子
//
// 接口：
//
//	GET  /                          网页（static 目录，go:embed 打进程序里）
//	GET  /api/state                 当前状态的 JSON（sim.State）
//	GET  /api/stream                Server-Sent Events：连上先推一次当前状态，之后每走一步推一次
//	POST /api/scenario/{name}       注入场景：crash、spike、distort、squeeze、reset；暴跌、拉升可以带 ?percent=20
//	POST /api/control/{op}          pause（暂停）、resume（继续）、step（暂停时单步走一个模拟分钟）
//
// 只用标准库：推送用 SSE（浏览器的 EventSource 自带断线重连），不需要 WebSocket。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jinxue-jay/perp-engine/sim"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18090", "监听地址")
	speed := flag.Duration("speed", 200*time.Millisecond, "每推进 1 个模拟分钟用多少真实时间；默认 200ms，8 小时一次的资金费大约每 1.6 分钟结算一次")
	seed := flag.Int64("seed", 1, "随机种子：同样的种子、同样的操作，结果完全一样")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Stdout, *addr, *speed, *seed); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run 启动模拟和 HTTP 服务，把网页地址打印到 out，直到 ctx 结束（Ctrl-C）。
func run(ctx context.Context, out io.Writer, addr string, speed time.Duration, seed int64) error {
	if speed <= 0 {
		return fmt.Errorf("-speed 必须大于 0，实际是 %v", speed)
	}
	ln, err := net.Listen("tcp", addr) // 先监听：端口被占用时马上报错，打印出来的地址也是真正在用的
	if err != nil {
		return fmt.Errorf("监听 %s 失败：%w", addr, err)
	}
	live := sim.NewLive(sim.Config{Seed: seed}, speed)
	go live.Run(ctx)

	srv := &http.Server{Handler: newHandler(live, ctx.Done()), ReadHeaderTimeout: 5 * time.Second}
	fmt.Fprintf(out, "永续合约看盘：http://%s/\n", ln.Addr())
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	// SSE 连接也盯着 ctx.Done()，会自己结束，Shutdown 不用干等
	shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
