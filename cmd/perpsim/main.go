// perpsim 是永续合约引擎的场景模拟器：用 price 包的模拟行情源算指数价格、标记价格和资金费率，
// 驱动引擎跑三个场景，打印一份带数字的中文叙述。
//
//	go run ./cmd/perpsim                       # 三个场景都跑
//	go run ./cmd/perpsim -scenario crash       # 只跑暴跌引发连环强平
//	go run ./cmd/perpsim -scenario crash -seed 7   # 换一个随机种子：行情的随机游走和噪声不一样，数字跟着变
//
// 场景：normal（场景 1，正常交易和资金费）、crash（场景 2，暴跌引发连环强平、保险基金赔付、ADL）、
// isolated（场景 3，逐仓和全仓）。也可以写成 1、2、3。
//
// 同样的场景和种子，输出完全一样：时间来自模拟行情源，不读时钟；全部整数运算；不依赖 map 的遍历顺序。
// 每条命令之后都做一次全量对账（engine.CheckInvariants），对不上直接 panic。
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func main() {
	scenario := flag.String("scenario", "all", "跑哪个场景：normal（正常交易和资金费）、crash（暴跌引发连环强平）、isolated（逐仓和全仓），或者 all")
	seed := flag.Int64("seed", 1, "随机种子：同样的场景和种子，输出完全一样")
	flag.Parse()
	if err := run(os.Stdout, *scenario, *seed); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

// scenarios 按顺序列出三个场景：名字、编号和实现。
var scenarios = []struct {
	name, number string
	run          func(io.Writer, int64) *Stats
}{
	{"normal", "1", scenario1},
	{"crash", "2", scenario2},
	{"isolated", "3", scenario3},
}

// run 跑一个场景（名字或编号），或者按顺序跑全部三个（all）。
func run(w io.Writer, scenario string, seed int64) error {
	ran := false
	for _, sc := range scenarios {
		if scenario != "all" && scenario != sc.name && scenario != sc.number {
			continue
		}
		if ran {
			fmt.Fprintln(w)
		}
		sc.run(w, seed)
		ran = true
	}
	if !ran {
		return fmt.Errorf("perpsim：不认识的场景 %q，可以是 normal、crash、isolated（也可以写 1、2、3）或者 all", scenario)
	}
	return nil
}
