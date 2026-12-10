package main

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/jinxue-jay/perp-engine/engine"
	"github.com/jinxue-jay/perp-engine/price"
)

// runScenario 跑一个场景，检查结束时的对账（资金守恒、多空持仓相等、全部不变量）都通过，返回统计和输出。
// 模拟器每条命令之后都调用 CheckInvariants，对不上会直接 panic，所以跑完本身就说明中间每一步都对得上。
func runScenario(t *testing.T, f func(io.Writer, int64) *Stats, seed int64) (*Stats, string) {
	t.Helper()
	var buf bytes.Buffer
	st := f(&buf, seed)
	out := buf.String()
	if st.Err != nil {
		t.Fatalf("场景结束时对账失败：%v", st.Err)
	}
	for _, s := range []string{"资金守恒", "多空持仓相等", "CheckInvariants（全部不变量）：通过"} {
		if !strings.Contains(out, s) {
			t.Errorf("输出里没有 %q", s)
		}
	}
	if strings.Contains(out, "对不上") {
		t.Errorf("核对没通过：\n%s", out)
	}
	return st, out
}

func wantContains(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Errorf("输出里应该有 %q", p)
		}
	}
}

// 场景 1：正常交易，跑过一次 8 小时结算。资金费率由平均溢价按公式算出来，为正，多头付钱给空头，
// 舍入差额（每个仓位最多 1e-6 USDT）进保险基金；行情平稳，没有人被强平。
func TestScenario1_NormalTradingAndFunding(t *testing.T) {
	st, out := runScenario(t, scenario1, 1)
	if len(st.Funding) != 1 {
		t.Fatalf("应该正好结算一次资金费，实际 %d 次", len(st.Funding))
	}
	f := st.Funding[0]
	if f.Samples != 61 {
		t.Errorf("07:00–08:00 每分钟一个溢价样本，应该是 61 个，实际 %d", f.Samples)
	}
	if f.Rate <= 0 || f.Rate != price.FundingRate(f.AvgPremium, engine.DefaultSymbols()[0].FundingRateCap()) {
		t.Errorf("合约比现货贵，资金费率应该为正并且等于 FundingRate(平均溢价)：%+v", f)
	}
	n := st.Events[engine.EvFunding]
	if n < 4 {
		t.Errorf("四个用户都有仓位，至少 4 个资金费事件，实际 %d", n)
	}
	if st.Insurance < 0 || st.Insurance > int64(n) {
		t.Errorf("保险基金只收到舍入差额，应该在 [0, %d] 里，实际 %d", n, st.Insurance)
	}
	if st.Events[engine.EvLiquidation] != 0 {
		t.Errorf("行情平稳，不应该有强平")
	}
	wantContains(t, out, "资金费率 = 平均溢价 + clamp", "付款合计", "舍入差额", "多头付钱给空头")
}

// 场景 2：连环强平，规则 16 的每一步都要真的走到：撤单、分档部分强平（救回来一次）、按破产价格强平、
// 保险基金赔付、ADL（减到不止一个对手方）；离谱的现货报价被指数过滤；逐仓强平不动钱包。
func TestScenario2_CascadeLiquidations(t *testing.T) {
	st, out := runScenario(t, scenario2, 1)
	switch {
	case st.PartialFills == 0 || st.Rescued == 0:
		t.Errorf("应该有部分强平成交、并且有人部分强平以后恢复健康：%+v", st)
	case st.Payouts == 0:
		t.Errorf("跳空时保险基金应该赔付：%+v", st)
	case st.Events[engine.EvADL] < 2:
		t.Errorf("保险基金放宽价格以后还接不住的部分应该 ADL，减到不止一个对手方：%+v", st)
	}
	for _, who := range []string{"dave", "bob", "alice", "carol/逐仓", "henry"} {
		if !slices.Contains(st.Liquidated, who) {
			t.Errorf("%s 应该被强平，实际被强平的是 %v", who, st.Liquidated)
		}
	}
	if st.Wallets["carol"] <= 0 {
		t.Errorf("carol 是逐仓，强平不应该动她的钱包：%d", st.Wallets["carol"])
	}
	if st.InsuranceIn <= 0 || st.InsuranceOut <= 0 || st.Insurance != 1_000*engine.USDT+st.InsuranceIn-st.InsuranceOut {
		t.Errorf("保险基金的进出对不上：开始 1,000，进 %d，出 %d，最后 %d", st.InsuranceIn, st.InsuranceOut, st.Insurance)
	}
	wantContains(t, out, "→ 偏离", "第 1 步 撤单", "第 2 步 分档部分强平", "部分强平以后恢复健康",
		"第 3 步 全部强平", "第 4 步 保险基金接手", "第 5 步 ADL", "第 1 名", "第 2 名", "保险基金 1,000.00 →")
}

// 场景 2 换随机种子也一定走到保险基金赔付和 ADL：剧本留的余量够大，随机游走和噪声改变不了结局。
func TestScenario2_PayoutAndADLForManySeeds(t *testing.T) {
	for seed := int64(1); seed <= 10; seed++ {
		st, _ := runScenario(t, scenario2, seed)
		if st.Payouts == 0 || st.Events[engine.EvADL] == 0 || st.Rescued == 0 {
			t.Errorf("种子 %d：保险基金赔付 %d 次、ADL %d 次、部分强平后救回来 %d 次，都应该大于 0",
				seed, st.Payouts, st.Events[engine.EvADL], st.Rescued)
		}
	}
}

// 场景 3：同样的仓位，逐仓先被强平，但只亏掉仓位的保证金（约 500 + 手续费），钱包里剩下的不动；
// 全仓扛过了第一次下跌，第二次下跌被强平，亏掉整个钱包。
func TestScenario3_IsolatedVersusCross(t *testing.T) {
	st, out := runScenario(t, scenario3, 1)
	if !slices.Equal(st.Liquidated, []string{"bob/逐仓", "alice"}) {
		t.Errorf("应该先强平逐仓的 bob，再强平全仓的 alice：%v", st.Liquidated)
	}
	if st.Wallets["alice"] != 0 {
		t.Errorf("alice（全仓）应该亏掉整个钱包，实际剩 %d", st.Wallets["alice"])
	}
	if b := st.Wallets["bob"]; b < 490*engine.USDT || b > 500*engine.USDT {
		t.Errorf("bob（逐仓）应该只亏掉 500 保证金和手续费，钱包剩 490–500，实际 %d", b)
	}
	wantContains(t, out, "强平 bob（逐仓）", "强平 alice（全仓）", "钱包里剩下的钱一分没动")
}

// 同样的场景和种子，输出完全一样；换一个种子，行情不一样，数字跟着变。
func TestOutputIsDeterministic(t *testing.T) {
	var a, b, c bytes.Buffer
	for _, x := range []struct {
		w    *bytes.Buffer
		seed int64
	}{{&a, 1}, {&b, 1}, {&c, 2}} {
		if err := run(x.w, "all", x.seed); err != nil {
			t.Fatal(err)
		}
	}
	if a.String() != b.String() {
		t.Error("同样的参数跑两遍，输出不一样")
	}
	if a.String() == c.String() {
		t.Error("换了种子，输出却一模一样")
	}
}

// 命令行可以用名字（normal、crash、isolated），也可以用编号（1、2、3），输出一样；不认识的场景报错。
func TestRunScenarioNames(t *testing.T) {
	for _, sc := range scenarios {
		var byName, byNumber bytes.Buffer
		if err := run(&byName, sc.name, 1); err != nil {
			t.Fatal(err)
		}
		if err := run(&byNumber, sc.number, 1); err != nil {
			t.Fatal(err)
		}
		if byName.String() != byNumber.String() || byName.Len() == 0 {
			t.Errorf("-scenario %s 和 -scenario %s 的输出应该一样", sc.name, sc.number)
		}
	}
	for _, bad := range []string{"4", "liquidation", ""} {
		if err := run(io.Discard, bad, 1); err == nil {
			t.Errorf("不认识的场景 %q 应该报错", bad)
		}
	}
}
