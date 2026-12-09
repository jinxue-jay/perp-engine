package sim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// Live 在一个 goroutine 里跑 Sim，按真实时间推进模拟时钟，把每一步的状态快照发布出去。网页服务用它。
//
// 并发模型是"单写者"，和交易所的撮合服务一样：
//
//   - 只有 Run 所在的 goroutine 碰 Sim（也就碰引擎）：推进模拟、注入场景、暂停、单步都在这里做。
//     别的 goroutine（HTTP 处理函数）通过 Do 把请求发进 reqs 通道，等它做完；
//   - 每做完一件事就生成一个 Frame（State 快照 + 编码好的 JSON），用 atomic.Pointer 发布。
//     Frame 发布以后谁都不再改它，HTTP 处理函数随便读，不用加锁，也碰不到引擎；
//   - 每个 Frame 带一个 next 通道，下一帧发布时关闭。SSE 处理函数等在上面，有新帧就推；
//     客户端慢了也不会堵住模拟，它下次直接拿到最新的一帧（每一帧都是完整的状态，跳过中间的没关系）。
type Live struct {
	every time.Duration // 每推进一个模拟分钟用多少真实时间
	reqs  chan request
	cur   atomic.Pointer[Frame]

	// 下面这些只在 Run 的 goroutine 里读写（NewLive 里初始化时还没有别的 goroutine）
	sim     *Sim
	paused  bool
	version uint64
}

// Frame 是发布出去的一帧：某个时刻的完整状态。不可变。
type Frame struct {
	Version uint64 // 从 1 开始，每发布一帧加 1（重置也不归零），SSE 的 id 用它
	State   *State
	JSON    []byte        // State 编码好的 JSON：所有客户端共用，每帧只编码一次
	next    chan struct{} // 下一帧发布时关闭
}

// Next 返回一个通道，下一帧发布时它会被关闭。
func (f *Frame) Next() <-chan struct{} { return f.next }

// request 是发给模拟 goroutine 的一个请求：场景名，或者 pause、resume、step。
type request struct {
	op      string
	percent int
	done    chan error // 容量 1：模拟 goroutine 回复的时候不会因为请求方已经走了而卡住
}

// 控制命令：暂停、继续、暂停时单步走一个模拟分钟。
var controls = []string{"pause", "resume", "step"}

// IsControl 判断 op 是不是控制命令。
func IsControl(op string) bool {
	for _, c := range controls {
		if c == op {
			return true
		}
	}
	return false
}

// ErrUnknownOp：既不是场景也不是控制命令。
var ErrUnknownOp = errors.New("不认识的操作")

// NewLive 创建模拟（第 0 步）并发布第一帧。every 是每推进一个模拟分钟用的真实时间，必须大于 0。
func NewLive(cfg Config, every time.Duration) *Live {
	if every <= 0 {
		panic(fmt.Sprintf("sim：每个模拟分钟用的真实时间必须大于 0，实际是 %v", every))
	}
	l := &Live{every: every, reqs: make(chan request), sim: New(cfg)}
	l.publish()
	return l
}

// Latest 返回最新的一帧。任何 goroutine 都可以调用。
func (l *Live) Latest() *Frame { return l.cur.Load() }

// Run 推进模拟，直到 ctx 结束。只能调用一次；Sim 只在这个 goroutine 里用。
func (l *Live) Run(ctx context.Context) {
	t := time.NewTicker(l.every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if l.paused || l.sim.Halted() != nil {
				continue
			}
			l.sim.Step()
			l.publish()
		case r := <-l.reqs:
			err := l.handle(r)
			l.publish() // 先发布再回复：Do 返回的时候，最新的一帧里已经有这次操作的结果了
			r.done <- err
		}
	}
}

// Do 让模拟 goroutine 执行一个操作（场景或者控制命令），等它做完，返回结果。任何 goroutine 都可以调用；
// Run 没在跑的时候会一直等到 ctx 结束。percent 是暴跌、拉升的幅度（0 表示默认）。
func (l *Live) Do(ctx context.Context, op string, percent int) error {
	if !IsScenario(op) && !IsControl(op) {
		return fmt.Errorf("%w：%q", ErrUnknownOp, op)
	}
	r := request{op: op, percent: percent, done: make(chan error, 1)}
	select {
	case l.reqs <- r:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-r.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// handle 在模拟 goroutine 里执行一个请求。
func (l *Live) handle(r request) error {
	switch r.op {
	case "pause":
		l.paused = true
	case "resume":
		l.paused = false
	case "step":
		if !l.paused {
			return errors.New("先暂停才能单步")
		}
		if err := l.sim.Halted(); err != nil {
			return ErrHalted
		}
		l.sim.Step()
	default:
		return l.sim.Inject(r.op, r.percent)
	}
	return nil
}

// publish 生成一帧并发布，然后关闭上一帧的 next 通道，叫醒等在上面的 SSE 处理函数。
// 先 Swap 再 close：被叫醒的人 Load 到的一定是这一帧或者更新的。
func (l *Live) publish() {
	st := l.sim.State()
	st.Paused = l.paused
	st.StepMillis = l.every.Milliseconds()
	b, err := json.Marshal(st)
	if err != nil {
		panic(fmt.Sprintf("sim：状态编码成 JSON 失败：%v", err)) // State 里只有数字、字符串和切片，不会失败
	}
	l.version++
	f := &Frame{Version: l.version, State: st, JSON: b, next: make(chan struct{})}
	if old := l.cur.Swap(f); old != nil {
		close(old.next)
	}
}
