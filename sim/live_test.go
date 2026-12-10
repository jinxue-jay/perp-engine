package sim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// startLive 跑一个每 1 毫秒走一步的 Live，测试结束时停下并等 Run 返回。
func startLive(t *testing.T, seed int64) (*Live, context.Context) {
	t.Helper()
	l := NewLive(Config{Seed: seed}, time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		l.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return l, ctx
}

// waitFrame 等到最新一帧满足 cond；连续 5 秒没有新帧就算失败。
func waitFrame(t *testing.T, l *Live, what string, cond func(*State) bool) *Frame {
	t.Helper()
	// 超时只看"有没有进展"：每来一个新帧就重新计时，连续 5 秒没有新帧才算卡住。
	// 不能给整个等待定一个总时限：go test -race ./... 时几个包一起跑，机器慢了，走几百步就可能超过 5 秒，
	// 那是慢，不是卡住。
	for f := l.Latest(); ; f = l.Latest() {
		if cond(f.State) {
			return f
		}
		select {
		case <-f.Next():
		case <-time.After(5 * time.Second):
			t.Fatalf("连续 5 秒没有新帧，模拟卡住了：%s", what)
		}
	}
}

// 一个 goroutine 跑模拟，四个 goroutine 同时读快照、等新帧，主 goroutine 注入场景、暂停、单步、重置。
// 要用 go test -race 跑：谁绕过了"单写者"（别的 goroutine 直接碰 Sim、发布帧不是原子的、
// 快照和模拟共享了可变的切片），竞态检测器就会报出来。
func TestLiveConcurrentReadersAndOps(t *testing.T) {
	l, ctx := startLive(t, 4)
	stop := make(chan struct{})
	errs := make(chan error, 16)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := l.Latest()
			for {
				// 把快照里的东西都读一遍：只读，不应该和模拟 goroutine 有任何共享的可变数据
				if !json.Valid(f.JSON) {
					errs <- fmt.Errorf("第 %d 帧的 JSON 不合法", f.Version)
				}
				n := 0
				for _, ev := range f.State.Events {
					n += len(ev.Text) + len(ev.Lines) + len(ev.Tags)
				}
				for _, c := range f.State.Traders {
					n += int(c.Size) + len(c.Badges)
				}
				for _, p := range f.State.History {
					n += int(p.Mark)
				}
				_ = n
				select {
				case <-stop:
					return
				case <-f.Next():
					next := l.Latest()
					if next.Version <= f.Version {
						errs <- fmt.Errorf("帧的版本应该递增：%d → %d", f.Version, next.Version)
					}
					f = next
				case <-time.After(5 * time.Second):
					errs <- errors.New("5 秒没有新的一帧")
					return
				}
			}
		}()
	}

	for _, op := range []string{"crash", "spike", "distort", "squeeze"} {
		if err := l.Do(ctx, op, 0); err != nil {
			t.Fatalf("%s：%v", op, err)
		}
		steps := l.Latest().State.Steps
		waitFrame(t, l, op+" 之后再走 15 步", func(s *State) bool { return s.Steps >= steps+15 })
	}

	// 暂停：之后不再出新帧；单步正好走一步；继续以后接着走
	if err := l.Do(ctx, "pause", 0); err != nil {
		t.Fatal(err)
	}
	paused := l.Latest()
	if !paused.State.Paused {
		t.Fatal("暂停以后发布的那一帧应该是 Paused")
	}
	time.Sleep(30 * time.Millisecond) // 30 个 tick 的时间
	if l.Latest().Version != paused.Version {
		t.Fatal("暂停的时候不应该再发布新的帧")
	}
	if err := l.Do(ctx, "step", 0); err != nil {
		t.Fatal(err)
	}
	if got := l.Latest().State.Steps; got != paused.State.Steps+1 {
		t.Fatalf("暂停时单步应该正好走一步：%d → %d", paused.State.Steps, got)
	}
	if err := l.Do(ctx, "resume", 0); err != nil {
		t.Fatal(err)
	}
	if err := l.Do(ctx, "step", 0); err == nil {
		t.Error("没暂停的时候单步应该报错")
	}
	steps := l.Latest().State.Steps
	waitFrame(t, l, "继续以后接着走", func(s *State) bool { return s.Steps > steps+5 })

	if err := l.Do(ctx, "reset", 0); err != nil {
		t.Fatal(err)
	}
	if s := l.Latest().State; s.Steps != 0 || len(s.Events) != 1 {
		t.Fatalf("重置以后应该回到第 0 步，只有\"模拟开始\"一条事件：第 %d 步，%d 条事件", s.Steps, len(s.Events))
	}
	if err := l.Do(ctx, "bogus", 0); !errors.Is(err, ErrUnknownOp) {
		t.Errorf("不认识的操作应该返回 ErrUnknownOp，实际 %v", err)
	}

	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// 发布出去的帧不可变：过了几百步（价格曲线的窗口已经滚动、事件不停地加），早先的帧重新编码一遍，
// 还和它发布时的 JSON 一模一样。快照要是和模拟共享了切片（比如直接把 history 交出去），这里就会变。
func TestFramesAreImmutable(t *testing.T) {
	l, ctx := startLive(t, 6)
	var kept []*Frame
	for len(kept) < 40 {
		f := l.Latest()
		kept = append(kept, f)
		waitFrame(t, l, "下一帧", func(s *State) bool { return s.Steps >= f.State.Steps+10 })
	}
	if err := l.Do(ctx, "crash", 0); err != nil {
		t.Fatal(err)
	}
	last := kept[len(kept)-1].State.Steps
	waitFrame(t, l, "再走 400 步，价格曲线的窗口整个滚过去", func(s *State) bool { return s.Steps > last+HistoryLen+40 })
	for _, f := range kept {
		b, err := json.Marshal(f.State)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, f.JSON) {
			t.Fatalf("第 %d 帧（第 %d 步）发布以后被改过了", f.Version, f.State.Steps)
		}
	}
}

// Run 没在跑的时候，Do 等到 ctx 结束就返回，不会永远卡住；NewLive 不接受 0 的速度。
func TestLiveDoWithoutRun(t *testing.T) {
	l := NewLive(Config{Seed: 1}, time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.Do(ctx, "crash", 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Run 没在跑，Do 应该等到超时：%v", err)
	}
	if f := l.Latest(); f.Version != 1 || f.State.Steps != 0 {
		t.Errorf("NewLive 应该已经发布了第 0 步的第一帧：%+v", f.State)
	}
	defer func() {
		if recover() == nil {
			t.Error("速度为 0 应该 panic")
		}
	}()
	NewLive(Config{Seed: 1}, 0)
}
