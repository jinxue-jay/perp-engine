package engine

import (
	"cmp"
	"fmt"
	"maps"
	"slices"

	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// market 是一个交易对：参数、订单簿和外面送进来的价格。
type market struct {
	cfg   SymbolConfig
	scale int64
	book  *matching.OrderBook

	mark        int64 // 标记价格，0 表示还没收到过 CmdMarkPrice（规则 12.2：之前不能下单）
	index       int64 // 指数价格，只用来展示，引擎的计算都用标记价格
	lastTrade   int64 // 最新成交价，0 表示还没有成交（ADL 不经过订单簿，不算成交）
	fundingRate int64 // 最近一次结算的资金费率
	fundingTime int64 // 最近一次结算的时间
}

// account 是一个账户：一个 USDT 钱包（规则 1），加上每个交易对的设置和仓位。
type account struct {
	id          uint64
	wallet      int64                 // 可以是负数：亏损超过了权益（穿仓，规则 15）
	orderMargin int64                 // 所有挂单占用的保证金之和（规则 9），等于 Σ orders[i].Margin
	positions   map[string]*position  // 碰过的交易对才有；没有的按默认设置、零仓位算，见 view
	orders      map[uint64]*OpenOrder // 这个账户挂在簿上的订单，是 Engine.orders 的子集
	// reportedDeficit 是上一个穿仓事件报出去的、还没补上的缺口（规则 15）。同一个缺口只报一次：
	// 下一次检查时缺口没变（保险基金还是没钱、用户也没充值），就不再发事件。不欠钱了就清零。
	reportedDeficit int64
}

// position 是一个账户在一个交易对上的设置（规则 2）和仓位（规则 3）。单向持仓，所以每个交易对只有一个。
type position struct {
	symbol    string
	leverage  int64
	mode      MarginMode
	size      int64 // 有符号：多为正、空为负
	cost      int64 // 开仓成本，≥ 0
	isoMargin int64 // 逐仓保证金（规则 8）；全仓仓位永远是 0
}

// Engine 是永续合约引擎的状态机。所有方法都只能在同一个 goroutine 里调用。
type Engine struct {
	markets  map[string]*market
	names    []string // 交易对名字，排好序：凡是要遍历交易对的地方都按这个顺序
	accounts map[uint64]*account
	orders   map[uint64]*OpenOrder // 所有挂单

	insurance int64 // 保险基金（规则 18）
	fees      int64 // 手续费账户（规则 5）
	deposited int64 // 累计充值，含保险基金注资（不变量 2）
	withdrawn int64 // 累计提现

	nextOrderID uint64
	lastSeq     uint64
	lastTime    int64
	// riskChecked 表示上一条命令是处理成功的 CmdMarkPrice 或 CmdFunding，跑过了强平检查。
	// 只有这时不变量 5、6（所有仓位健康、没仓位的账户不欠钱）才必须成立：
	// 两次标记价格之间，用户自己的成交也可能让账户变得不健康，要等下一次检查。
	riskChecked bool

	cur *applyCtx // 正在处理的命令的临时状态
}

// applyCtx 记下这条命令改过的钱包、仓位和保险基金原来的值，命令处理完时据此发出 EvPosition、EvWallet、EvInsurance。
type applyCtx struct {
	events    []Event
	wallets   map[uint64]int64
	positions map[posKey]posState
	insurance int64
}

type posKey struct {
	user   uint64
	symbol string
}

type posState struct {
	size, cost, isoMargin int64
}

// New 创建一个空的引擎。交易对参数不合法时 panic。
func New(symbols []SymbolConfig) *Engine {
	e := &Engine{
		markets:     make(map[string]*market),
		accounts:    make(map[uint64]*account),
		orders:      make(map[uint64]*OpenOrder),
		nextOrderID: 1,
	}
	for _, s := range symbols {
		if err := s.validate(); err != nil {
			panic(fmt.Sprintf("engine: 交易对 %q 的参数不合法：%v", s.Name, err))
		}
		if e.markets[s.Name] != nil {
			panic(fmt.Sprintf("engine: 交易对 %q 重复了", s.Name))
		}
		s.Tiers = slices.Clone(s.Tiers) // 不和调用方共用底层数组
		e.markets[s.Name] = &market{cfg: s, scale: s.Scale(), book: matching.NewOrderBook()}
		e.names = append(e.names, s.Name)
	}
	slices.Sort(e.names)
	return e
}

// Apply 处理一条命令，返回结果和产生的事件。cmd.Seq 必须正好是上一条命令的 Seq + 1。
// 被拒绝的命令只产生一个 EvRejected，除了 Seq 和时间，状态没有任何变化。
func (e *Engine) Apply(cmd Command) Result {
	if cmd.Seq != e.lastSeq+1 {
		panic(fmt.Sprintf("engine: 命令序号不连续：上一条是 %d，这一条是 %d", e.lastSeq, cmd.Seq))
	}
	e.lastSeq, e.lastTime, e.riskChecked = cmd.Seq, cmd.Time, false
	e.cur = &applyCtx{wallets: make(map[uint64]int64), positions: make(map[posKey]posState), insurance: e.insurance}
	defer func() { e.cur = nil }()

	res := Result{Seq: cmd.Seq}
	switch cmd.Type {
	case CmdDeposit:
		e.deposit(cmd, &res)
	case CmdWithdraw:
		e.withdraw(cmd, &res)
	case CmdFundInsurance:
		e.fundInsurance(cmd, &res)
	case CmdSetLeverage:
		e.setLeverage(cmd, &res)
	case CmdSetMarginMode:
		e.setMarginMode(cmd, &res)
	case CmdAdjustMargin:
		e.adjustMargin(cmd, &res)
	case CmdPlaceOrder:
		e.placeOrder(cmd, &res)
	case CmdCancelOrder:
		e.cancelOrder(cmd, &res)
	case CmdMarkPrice:
		e.markPrice(cmd, &res)
	case CmdFunding:
		e.funding(cmd, &res)
	default:
		e.reject(cmd, &res, "未知命令")
	}
	e.flush()

	for i := range e.cur.events {
		ev := &e.cur.events[i]
		ev.Seq, ev.Index, ev.Time = cmd.Seq, i, cmd.Time
	}
	res.Events = e.cur.events
	return res
}

// ---------- 充值、提现、注资（规则 1、11、18）----------

func (e *Engine) deposit(cmd Command, res *Result) {
	switch {
	case cmd.UserID == 0:
		e.reject(cmd, res, "账户 ID 不能是 0")
	case cmd.Amount <= 0 || cmd.Amount > MaxAmount:
		e.reject(cmd, res, "金额不合法")
	default:
		a := e.account(cmd.UserID)
		e.addWallet(a, cmd.Amount)
		e.deposited += cmd.Amount
		e.emit(Event{Type: EvDeposit, UserID: a.id, Amount: cmd.Amount})
	}
}

// withdraw 提现，不能超过可提金额（规则 11）：可以用浮盈开仓，但不能提走浮盈。
func (e *Engine) withdraw(cmd Command, res *Result) {
	a := e.accounts[cmd.UserID]
	switch {
	case cmd.UserID == 0:
		e.reject(cmd, res, "账户 ID 不能是 0")
	case cmd.Amount <= 0 || cmd.Amount > MaxAmount:
		e.reject(cmd, res, "金额不合法")
	case a == nil || e.withdrawable(a) < cmd.Amount:
		e.reject(cmd, res, "可提金额不够")
	default:
		e.addWallet(a, -cmd.Amount)
		e.withdrawn += cmd.Amount
		e.emit(Event{Type: EvWithdraw, UserID: a.id, Amount: cmd.Amount})
	}
}

// fundInsurance 给保险基金注资，计入充值总额（规则 18）。
func (e *Engine) fundInsurance(cmd Command, res *Result) {
	if cmd.Amount <= 0 || cmd.Amount > MaxAmount {
		e.reject(cmd, res, "金额不合法")
		return
	}
	e.insurance += cmd.Amount
	e.deposited += cmd.Amount
	e.emit(Event{Type: EvInsuranceFunded, Amount: cmd.Amount})
}

// ---------- 交易对设置（规则 2、8）----------

// setLeverage 改杠杆（规则 2）：范围是 1 到第 1 档的最大杠杆；现有仓位和挂单要满足新杠杆的上限；
// 改完以后挂单保证金按新杠杆重算，可用余额不能小于 0。逐仓仓位已经转进去的保证金不动。
func (e *Engine) setLeverage(cmd Command, res *Result) {
	m := e.markets[cmd.Symbol]
	switch {
	case cmd.UserID == 0:
		e.reject(cmd, res, "账户 ID 不能是 0")
		return
	case m == nil:
		e.reject(cmd, res, "交易对不存在")
		return
	case cmd.Leverage < 1 || cmd.Leverage > m.cfg.Tiers[0].MaxLeverage:
		e.reject(cmd, res, "杠杆不合法")
		return
	}
	a := e.account(cmd.UserID)
	p := e.position(a, m.cfg.Name)
	// 杠杆上限：和规则 12.5 一样看最坏情况（所有买单都成交，或者所有卖单都成交），这里按标记价格算名义价值
	buys, _ := a.resting(m.cfg.Name, matching.Buy)
	sells, _ := a.resting(m.cfg.Name, matching.Sell)
	if worst := worstPosition(p.size, buys, sells); worst > 0 && m.notional(m.mark, worst) > m.leverageCap(cmd.Leverage) {
		e.reject(cmd, res, "杠杆超过仓位允许的上限")
		return
	}

	// 先按新杠杆算，可用余额不够再改回去：被拒绝时状态不变
	old := p.leverage
	p.leverage = cmd.Leverage
	orders := e.ordersOf(a, m.cfg.Name)
	delta := int64(0)
	for _, o := range orders {
		delta += m.orderMargin(o, p.leverage) - o.Margin
	}
	if e.available(a)-delta < 0 {
		p.leverage = old
		e.reject(cmd, res, "可用余额不够")
		return
	}
	for _, o := range orders {
		e.setOrderMargin(a, o, m.orderMargin(o, p.leverage))
	}
	e.emit(Event{Type: EvLeverage, UserID: a.id, Symbol: m.cfg.Name, Leverage: cmd.Leverage})
}

// setMarginMode 改保证金模式（规则 2）：这个交易对有仓位或挂单时不能改。
func (e *Engine) setMarginMode(cmd Command, res *Result) {
	m := e.markets[cmd.Symbol]
	a := e.accounts[cmd.UserID]
	switch {
	case cmd.UserID == 0:
		e.reject(cmd, res, "账户 ID 不能是 0")
	case m == nil:
		e.reject(cmd, res, "交易对不存在")
	case cmd.MarginMode != Cross && cmd.MarginMode != Isolated:
		e.reject(cmd, res, "保证金模式不合法")
	case a.view(cmd.Symbol).size != 0 || len(e.ordersOf(a, cmd.Symbol)) > 0:
		e.reject(cmd, res, "有仓位或挂单时不能改保证金模式")
	default:
		a = e.account(cmd.UserID)
		e.position(a, m.cfg.Name).mode = cmd.MarginMode
		e.emit(Event{Type: EvMarginMode, UserID: a.id, Symbol: m.cfg.Name, Mode: cmd.MarginMode})
	}
}

// adjustMargin 追加（Amount > 0）或减少（Amount < 0）逐仓保证金（规则 8）。
// 追加以后可用余额不能小于 0（规则 10）；减少以后 IsolatedMargin ≥ 0，并且逐仓权益 ≥ IM。
func (e *Engine) adjustMargin(cmd Command, res *Result) {
	m := e.markets[cmd.Symbol]
	switch {
	case cmd.UserID == 0:
		e.reject(cmd, res, "账户 ID 不能是 0")
		return
	case m == nil:
		e.reject(cmd, res, "交易对不存在")
		return
	case cmd.Amount == 0 || cmd.Amount > MaxAmount || cmd.Amount < -MaxAmount:
		e.reject(cmd, res, "金额不合法")
		return
	}
	var p *position
	a := e.accounts[cmd.UserID]
	if a != nil {
		p = a.positions[cmd.Symbol]
	}
	if p == nil || p.size == 0 || p.mode != Isolated {
		e.reject(cmd, res, "没有逐仓仓位")
		return
	}
	if cmd.Amount > 0 {
		// 钱从钱包转进逐仓保证金，可用余额正好少 Amount（逐仓保证金不算在可用余额里）
		if e.available(a)-cmd.Amount < 0 {
			e.reject(cmd, res, "可用余额不够")
			return
		}
	} else {
		rest := p.isoMargin + cmd.Amount
		if rest < 0 {
			e.reject(cmd, res, "逐仓保证金不够减")
			return
		}
		if rest+m.upnl(p) < initialMargin(m.notional(m.mark, p.size), p.leverage) {
			e.reject(cmd, res, "减少以后逐仓权益低于初始保证金")
			return
		}
	}
	e.touchPos(a, p)
	p.isoMargin += cmd.Amount
	e.addWallet(a, -cmd.Amount)
	e.emit(Event{Type: EvMarginAdjusted, UserID: a.id, Symbol: p.symbol, Amount: cmd.Amount, IsolatedMargin: p.isoMargin})
}

// ---------- 价格（规则 15）----------

// markPrice 收下新的指数价格和标记价格，然后做一遍强平检查。
func (e *Engine) markPrice(cmd Command, res *Result) {
	m := e.markets[cmd.Symbol]
	switch {
	case m == nil:
		e.reject(cmd, res, "交易对不存在")
		return
	case cmd.MarkPrice <= 0 || cmd.MarkPrice > MaxPrice:
		e.reject(cmd, res, "标记价格不合法")
		return
	case cmd.IndexPrice <= 0 || cmd.IndexPrice > MaxPrice:
		e.reject(cmd, res, "指数价格不合法")
		return
	}
	m.mark, m.index = cmd.MarkPrice, cmd.IndexPrice
	e.emit(Event{Type: EvMarkPrice, Symbol: m.cfg.Name, MarkPrice: m.mark, IndexPrice: m.index})
	e.checkRisk()
}

// ---------- 小工具 ----------

func (e *Engine) reject(cmd Command, res *Result, reason string) {
	res.Rejected = reason
	e.emit(Event{Type: EvRejected, Cmd: cmd.Type, UserID: cmd.UserID, Symbol: cmd.Symbol, OrderID: cmd.OrderID, Reason: reason})
}

func (e *Engine) emit(ev Event) { e.cur.events = append(e.cur.events, ev) }

func (e *Engine) newOrderID() uint64 {
	id := e.nextOrderID
	e.nextOrderID++
	return id
}

// account 返回账户，没有就建一个。只在确定要改状态时调用；只读的地方直接查 e.accounts，可能是 nil。
func (e *Engine) account(id uint64) *account {
	a := e.accounts[id]
	if a == nil {
		a = &account{id: id, positions: make(map[string]*position), orders: make(map[uint64]*OpenOrder)}
		e.accounts[id] = a
	}
	return a
}

// position 返回账户在这个交易对的仓位，没有就按默认设置建一个，并记下它原来的值（发 EvPosition 用）。
// 凡是要改仓位的地方都通过它拿；只读的地方用 account.view。
func (e *Engine) position(a *account, symbol string) *position {
	p := a.positions[symbol]
	if p == nil {
		p = &position{symbol: symbol, leverage: DefaultLeverage, mode: Cross}
		a.positions[symbol] = p
	}
	e.touchPos(a, p)
	return p
}

// view 返回仓位的副本，没有就是默认设置、零仓位。a 可以是 nil（还没有这个账户）。
func (a *account) view(symbol string) position {
	if a != nil {
		if p := a.positions[symbol]; p != nil {
			return *p
		}
	}
	return position{symbol: symbol, leverage: DefaultLeverage, mode: Cross}
}

// hasPosition 判断账户在任何交易对有没有仓位。
func (a *account) hasPosition() bool {
	for _, p := range a.positions {
		if p.size != 0 {
			return true
		}
	}
	return false
}

// accountIDs 返回所有账户 ID，从小到大。规则 14、15 都要求按账户 ID 的顺序处理。
func (e *Engine) accountIDs() []uint64 {
	return slices.Sorted(maps.Keys(e.accounts))
}

func (e *Engine) touchWallet(a *account) {
	if _, ok := e.cur.wallets[a.id]; !ok {
		e.cur.wallets[a.id] = a.wallet
	}
}

func (e *Engine) touchPos(a *account, p *position) {
	k := posKey{a.id, p.symbol}
	if _, ok := e.cur.positions[k]; !ok {
		e.cur.positions[k] = posState{p.size, p.cost, p.isoMargin}
	}
}

// addWallet 改钱包。所有改钱包的地方都走这里，命令结束时才能知道哪些钱包变了。
func (e *Engine) addWallet(a *account, delta int64) {
	if delta != 0 {
		e.touchWallet(a)
		a.wallet += delta
	}
}

// flush 在命令最后为变化了的仓位、钱包、保险基金各发一个事件，按账户、交易对排序，保证确定性。
func (e *Engine) flush() {
	keys := slices.SortedFunc(maps.Keys(e.cur.positions), func(x, y posKey) int {
		return cmp.Or(cmp.Compare(x.user, y.user), cmp.Compare(x.symbol, y.symbol))
	})
	for _, k := range keys {
		p := e.accounts[k.user].positions[k.symbol]
		if (posState{p.size, p.cost, p.isoMargin}) != e.cur.positions[k] {
			e.emit(Event{Type: EvPosition, UserID: k.user, Symbol: k.symbol, Size: p.size, Cost: p.cost,
				IsolatedMargin: p.isoMargin, Leverage: p.leverage, Mode: p.mode})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(e.cur.wallets)) {
		if w := e.accounts[id].wallet; w != e.cur.wallets[id] {
			e.emit(Event{Type: EvWallet, UserID: id, Wallet: w})
		}
	}
	if e.insurance != e.cur.insurance {
		e.emit(Event{Type: EvInsurance, Insurance: e.insurance, Amount: e.insurance - e.cur.insurance})
	}
}
