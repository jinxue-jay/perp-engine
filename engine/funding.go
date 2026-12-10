package engine

import "github.com/jinxue-jay/perp-engine/fixed"

// funding 是规则 14 的资金费结算：
//   - 按当前标记价格，每个仓位付或收 notional(mark, Size) × 资金费率。费率 > 0 时多仓付、空仓收，< 0 时反过来；
//   - 付款方 MulDiv(…, Ceil)，收款方 MulDiv(…, Floor)，差额（≥ 0）进保险基金，钱不会凭空多出来；
//   - 全仓仓位从钱包扣或加，逐仓仓位从 IsolatedMargin 扣或加；按账户 ID 顺序处理；
//   - 结算完立即做一次强平检查（规则 15）：付了资金费可能就不健康了；
//   - 费率绝对值超过这个交易对的上限（SymbolConfig.FundingRateCap，BTC 0.30%）时拒绝：price 包算出来的不会超过它，
//     超过了说明命令有问题；
//   - 命令的时间必须晚于这个交易对上次结算的时间，否则拒绝：价格服务崩溃以后重试、把同一期的 CmdFunding
//     又发了一遍，用户不会付两次资金费。上次结算的时间在快照里，恢复以后照样能挡住。
//
// 因为多空持仓量相等（不变量 1），按同一个标记价格算的多仓名义价值之和等于空仓的，
// 所以付款合计 ≥ 收款合计，差额只来自舍入，每个仓位最多 1 个最小单位。
func (e *Engine) funding(cmd Command, res *Result) {
	m := e.markets[cmd.Symbol]
	switch {
	case m == nil:
		e.reject(cmd, res, "交易对不存在")
		return
	case m.mark == 0:
		e.reject(cmd, res, "还没有标记价格")
		return
	case abs(cmd.FundingRate) > m.cfg.FundingRateCap():
		e.reject(cmd, res, "资金费率超出范围")
		return
	case cmd.Time <= m.fundingTime:
		e.reject(cmd, res, "这一期的资金费已经结算过：时间不晚于上次结算")
		return
	}
	rate := abs(cmd.FundingRate)
	var paid, received int64
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		p := a.positions[m.cfg.Name]
		if rate == 0 || p == nil || p.size == 0 {
			continue
		}
		n := m.notional(m.mark, p.size)
		var amount int64 // 正数是收，负数是付
		if (cmd.FundingRate > 0) == (p.size > 0) {
			amount = -fixed.MulDiv(n, rate, RateScale, fixed.Ceil)
			paid -= amount
		} else {
			amount = fixed.MulDiv(n, rate, RateScale, fixed.Floor)
			received += amount
		}
		if p.mode == Isolated {
			e.touchPos(a, p)
			p.isoMargin += amount
		} else {
			e.addWallet(a, amount)
		}
		e.emit(Event{Type: EvFunding, UserID: id, Symbol: p.symbol, Size: p.size, MarkPrice: m.mark,
			FundingRate: cmd.FundingRate, Amount: amount, Mode: p.mode})
	}
	e.insurance += paid - received
	m.fundingRate, m.fundingTime = cmd.FundingRate, cmd.Time
	e.checkRisk()
}
