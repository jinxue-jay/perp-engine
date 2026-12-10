// Package engine 是 U 本位永续合约的风控和清算引擎：账户、仓位、保证金、下单、成交结算、
// 资金费、强平、保险基金和自动减仓（ADL）。规格是 docs/设计.md，注释里的"规则 N"都指那里的编号；
// 代码和规则的对应关系见 docs/引擎实现.md。
//
// 和迷你交易所的撮合服务一样，它是一个单线程、确定性的状态机：
//   - 所有会改变状态的操作都是一条 Command，Apply 按顺序处理，返回 Result 和一串 Event；
//   - 不读时钟（时间在命令里），不依赖 map 的遍历顺序（账户按 ID、交易对按名字排序），
//     所以同样的命令序列一定得到同样的状态，StateHash 可以直接比较；
//   - 指数价格、标记价格、资金费率在引擎外面算好（price 包），作为命令进来，重放时结果完全一样。
//
// 订单簿直接用 mini-exchange/matching：撮合只管价格优先、时间优先，这个包管钱。
//
// 单位（设计.md 第 1 节），全部是整数：
//   - USDT 金额（钱包、保证金、盈亏、手续费、保险基金）：1e-6 USDT，见 USDT 常量；
//   - 价格：交易对的 tick；数量和仓位：交易对的数量步长，仓位多为正、空为负；
//   - 比率（手续费率、资金费率、维持保证金率）：1e-8，见 RateScale；
//   - 名义价值 notional(price, qty) = price × |qty| × Scale，单位 1e-6 USDT。
package engine

import (
	"errors"
	"fmt"

	"github.com/jinxue-jay/perp-engine/fixed"
	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// RateScale 是比率的单位：1 表示 1e-8，0.01% = 10_000，100% = RateScale。
const RateScale = fixed.RateScale

const (
	// USDT 是 1 USDT 等于多少个金额最小单位（1e-6 USDT）。写配置和测试时这样用：50 * USDT。
	USDT int64 = 1_000_000

	// MaxAmount 是单笔充值、提现、注资、调整逐仓保证金的上限：10 亿 USDT。
	MaxAmount int64 = 1e15
	// MaxPrice 是价格的上限（tick），MaxQty 是单笔数量和仓位绝对值的上限（步长）。
	// 两个相乘再乘 Scale 不能超出 int64，New 会检查，这样名义价值的乘法永远不会溢出。
	MaxPrice int64 = 1e9
	MaxQty   int64 = 1e7
	// DefaultLeverage 是没设置过的交易对的杠杆（规则 2）。
	DefaultLeverage int64 = 20
)

// 默认的两个交易对的名字。
const (
	BTCUSDT = "BTC-USDT-PERP"
	ETHUSDT = "ETH-USDT-PERP"
)

// MarginMode 是保证金模式。
type MarginMode string

const (
	Cross    MarginMode = "CROSS"    // 全仓：所有全仓仓位共用钱包
	Isolated MarginMode = "ISOLATED" // 逐仓：每个仓位单独一笔保证金，亏光了只影响这个仓位
)

// Tier 是维持保证金的一档（设计.md 第 2 节）。档位按仓位按标记价格算的名义价值选：
// 名义价值不超过 MaxNotional 的第一档；超过最后一档上限的也算最后一档。
type Tier struct {
	MaxNotional int64 `json:"max_notional"` // 这一档名义价值的上限（含），1e-6 USDT
	MaxLeverage int64 `json:"max_leverage"` // 这一档允许的最大杠杆
	MMR         int64 `json:"mmr"`          // 维持保证金率，1e-8
	Cum         int64 `json:"cum"`          // 速算扣除数，1e-6 USDT：MM = 名义价值 × MMR − Cum，跨档时 MM 连续
}

// SymbolConfig 是一个交易对的参数（设计.md 第 2 节）。
type SymbolConfig struct {
	Name           string `json:"name"`
	PriceDecimals  int    `json:"price_decimals"`  // 1 tick = 10^-PriceDecimals USDT
	QtyDecimals    int    `json:"qty_decimals"`    // 1 个数量步长 = 10^-QtyDecimals 个币
	MakerFeeRate   int64  `json:"maker_fee_rate"`  // 1e-8
	TakerFeeRate   int64  `json:"taker_fee_rate"`  // 1e-8
	PriceBand      int64  `json:"price_band"`      // 限价单离标记价格不能超过这个比例（规则 12.3），1e-8
	MarketSlippage int64  `json:"market_slippage"` // 市价单保护价离标记价格的比例（规则 12），1e-8
	ImpactNotional int64  `json:"impact_notional"` // 冲击名义价值（算溢价指数用，第 6 节），1e-6 USDT
	Tiers          []Tier `json:"tiers"`
}

// Scale 是名义价值公式里的 10^(6 − 价格小数位 − 数量小数位)：1 tick × 1 步长是多少个 1e-6 USDT。
func (c SymbolConfig) Scale() int64 {
	s := int64(1)
	for range 6 - c.PriceDecimals - c.QtyDecimals {
		s *= 10
	}
	return s
}

// FundingRateCap 是资金费率绝对值的上限（设计.md 第 6 节），由第 1 档推出来：
//
//	上限 = 0.75 × (1 ÷ 第 1 档最大杠杆 − 第 1 档 MMR)，向下取整到 1e-8
//
// 1 ÷ 最大杠杆 − MMR 是开满杠杆的新仓位离强平还有多远。上限只取它的 3/4：开满杠杆的仓位按上限付一次资金费，
// 还剩 1/4 的余量，价格没动就不会只因为资金费被强平。BTC 0.75 × (0.8% − 0.4%) = 0.30%，ETH 0.375%。
// 两次向下取整（先算 1 ÷ 最大杠杆，再乘 0.75）都让上限变小，偏保守。
func (c SymbolConfig) FundingRateCap() int64 {
	t := c.Tiers[0]
	imr := fixed.Div(RateScale, t.MaxLeverage, fixed.Floor) // 1 ÷ 最大杠杆，单位 1e-8
	return fixed.MulDiv(imr-t.MMR, 3, 4, fixed.Floor)
}

// DefaultSymbols 返回设计.md 第 2 节的两个交易对：BTC-USDT-PERP 和 ETH-USDT-PERP。
//
// BTC：价格 tick 0.1，数量步长 0.001，Scale = 10^(6−1−3) = 100。价格 500_000 就是 50,000.0 USDT，
// 数量 100 就是 0.1 BTC，名义价值 = 500_000 × 100 × 100 = 5_000_000_000，也就是 5,000 USDT。
// ETH：价格 tick 0.01，数量步长 0.01，Scale 也是 100。
func DefaultSymbols() []SymbolConfig {
	return []SymbolConfig{
		{
			Name: BTCUSDT, PriceDecimals: 1, QtyDecimals: 3,
			MakerFeeRate: 20_000, TakerFeeRate: 50_000, // 0.02% / 0.05%
			PriceBand: 5_000_000, MarketSlippage: 5_000_000, // ±5%
			ImpactNotional: 25_000 * USDT,
			Tiers: []Tier{
				{50_000 * USDT, 125, 400_000, 0},
				{250_000 * USDT, 100, 500_000, 50 * USDT},
				{1_000_000 * USDT, 50, 1_000_000, 1_300 * USDT},
				{5_000_000 * USDT, 20, 2_500_000, 16_300 * USDT},
				{20_000_000 * USDT, 10, 5_000_000, 141_300 * USDT},
			},
		},
		{
			Name: ETHUSDT, PriceDecimals: 2, QtyDecimals: 2,
			MakerFeeRate: 20_000, TakerFeeRate: 50_000,
			PriceBand: 5_000_000, MarketSlippage: 5_000_000,
			ImpactNotional: 20_000 * USDT,
			Tiers: []Tier{
				{10_000 * USDT, 100, 500_000, 0},
				{100_000 * USDT, 75, 650_000, 15 * USDT},
				{500_000 * USDT, 50, 1_000_000, 365 * USDT},
				{1_000_000 * USDT, 25, 2_000_000, 5_365 * USDT},
				{5_000_000 * USDT, 10, 5_000_000, 35_365 * USDT},
			},
		},
	}
}

// validate 检查交易对参数。参数错了引擎的很多推理就不成立了（比如"刚开的仓位一定健康"），所以 New 直接 panic。
func (c SymbolConfig) validate() error {
	switch {
	case c.Name == "":
		return errors.New("交易对名字为空")
	case c.PriceDecimals < 0 || c.QtyDecimals < 0 || c.PriceDecimals+c.QtyDecimals > 6:
		return errors.New("价格和数量的小数位加起来不能超过 6（USDT 金额只记到 1e-6）")
	case c.MakerFeeRate < 0 || c.MakerFeeRate >= RateScale || c.TakerFeeRate < 0 || c.TakerFeeRate >= RateScale:
		return errors.New("手续费率不合法")
	case c.PriceBand <= 0 || c.PriceBand >= RateScale || c.MarketSlippage <= 0 || c.MarketSlippage >= RateScale:
		return errors.New("价格带或市价单保护比例不合法")
	case c.ImpactNotional <= 0:
		return errors.New("冲击名义价值必须大于 0")
	case len(c.Tiers) == 0:
		return errors.New("没有维持保证金分档")
	}
	// MaxPrice × MaxQty × Scale 不能超出 int64，否则名义价值会溢出
	if MaxPrice > (1<<63-1)/MaxQty/c.Scale() {
		return errors.New("Scale 太大：MaxPrice × MaxQty × Scale 超出 int64")
	}
	for i, t := range c.Tiers {
		if t.MaxNotional <= 0 || t.MaxLeverage < 1 || t.MMR <= 0 || t.MMR >= RateScale || t.Cum < 0 {
			return fmt.Errorf("第 %d 档参数不合法", i+1)
		}
		// 初始保证金率 1/最大杠杆 必须大于维持保证金率：这样杠杆不超过上限时，刚开的仓位 IM > MM，一定健康
		if fixed.Mul(t.MMR, t.MaxLeverage) >= RateScale {
			return fmt.Errorf("第 %d 档的维持保证金率不小于 1/最大杠杆", i+1)
		}
		if i == 0 {
			if t.Cum != 0 {
				return errors.New("第 1 档的速算扣除数必须是 0")
			}
			continue
		}
		prev := c.Tiers[i-1]
		if t.MaxNotional <= prev.MaxNotional || t.MaxLeverage > prev.MaxLeverage || t.MMR < prev.MMR {
			return fmt.Errorf("第 %d 档没有比上一档更大、杠杆更低", i+1)
		}
		// cum_n = cum_(n−1) + 档下限_n × (MMR_n − MMR_(n−1))，档下限就是上一档的上限。必须正好整除，
		// 向下取整和向上取整的结果一样就说明除得尽
		lo := fixed.MulDiv(prev.MaxNotional, t.MMR-prev.MMR, RateScale, fixed.Floor)
		hi := fixed.MulDiv(prev.MaxNotional, t.MMR-prev.MMR, RateScale, fixed.Ceil)
		if lo != hi || t.Cum != prev.Cum+lo {
			return fmt.Errorf("第 %d 档的速算扣除数 %d 让维持保证金不连续", i+1, t.Cum)
		}
	}
	// 放在最后：前面已经检查过第 1 档的最大杠杆 ≥ 1
	if c.FundingRateCap() <= 0 {
		return errors.New("第 1 档的 1/最大杠杆 和维持保证金率太接近，资金费率上限算出来是 0")
	}
	return nil
}

// ---------- 命令 ----------

// CommandType 是命令类型（设计.md 第 12 节）。
type CommandType string

const (
	CmdDeposit       CommandType = "deposit"         // 充值：Amount
	CmdWithdraw      CommandType = "withdraw"        // 提现：Amount，不能超过可提金额（规则 11）
	CmdFundInsurance CommandType = "fund_insurance"  // 给保险基金注资：Amount（规则 18）
	CmdSetLeverage   CommandType = "set_leverage"    // 改杠杆：Symbol、Leverage（规则 2）
	CmdSetMarginMode CommandType = "set_margin_mode" // 改保证金模式：Symbol、MarginMode（规则 2）
	CmdAdjustMargin  CommandType = "adjust_margin"   // 调整逐仓保证金：Symbol、Amount（正数追加、负数减少，规则 8）
	CmdPlaceOrder    CommandType = "place_order"     // 下单（规则 12）
	CmdCancelOrder   CommandType = "cancel_order"    // 撤单：OrderID
	CmdMarkPrice     CommandType = "mark_price"      // 新的指数价格和标记价格：Symbol、IndexPrice、MarkPrice，之后做强平检查（规则 15）
	CmdFunding       CommandType = "funding"         // 资金费结算：Symbol、FundingRate，Time 必须晚于上次结算，之后做强平检查（规则 14）
)

// Command 是一条命令。不同类型只用到其中一部分字段。
type Command struct {
	Seq  uint64      `json:"seq"`  // 必须正好是上一条命令的 Seq + 1
	Time int64       `json:"time"` // 毫秒。引擎不读时钟，时间只从这里来
	Type CommandType `json:"type"`

	UserID uint64 `json:"user_id,omitempty"` // 账户 ID，从 1 开始（撮合引擎把 0 当成"不区分用户"，不做自成交保护）
	Symbol string `json:"symbol,omitempty"`

	// 下单
	Side       matching.Side        `json:"side,omitempty"`
	OrderType  matching.OrderType   `json:"order_type,omitempty"` // Limit 或 Market；不支持 StopLimit
	TIF        matching.TimeInForce `json:"tif,omitempty"`        // 只对限价单有效，零值是 GTC
	Price      int64                `json:"price,omitempty"`      // 限价单的价格；市价单忽略
	Qty        int64                `json:"qty,omitempty"`
	ReduceOnly bool                 `json:"reduce_only,omitempty"`

	// 撤单
	OrderID uint64 `json:"order_id,omitempty"`

	// 充值、提现、注资、调整逐仓保证金
	Amount int64 `json:"amount,omitempty"`

	// 设置
	Leverage   int64      `json:"leverage,omitempty"`
	MarginMode MarginMode `json:"margin_mode,omitempty"`

	// 价格和资金费
	IndexPrice  int64 `json:"index_price,omitempty"`
	MarkPrice   int64 `json:"mark_price,omitempty"`
	FundingRate int64 `json:"funding_rate,omitempty"` // 1e-8，> 0 时多仓付给空仓
}

// ---------- 事件 ----------

// EventType 是事件类型。
type EventType string

const (
	EvRejected        EventType = "rejected"         // 命令被拒绝，Reason 是原因，状态没有任何变化
	EvDeposit         EventType = "deposit"          // 充值入账：Amount
	EvWithdraw        EventType = "withdraw"         // 提现：Amount
	EvInsuranceFunded EventType = "insurance_funded" // 保险基金注资：Amount
	EvLeverage        EventType = "leverage"         // 杠杆改了：Leverage
	EvMarginMode      EventType = "margin_mode"      // 保证金模式改了：Mode
	EvMarginAdjusted  EventType = "margin_adjusted"  // 逐仓保证金调整：Amount（正数追加），IsolatedMargin 是调整后的值
	EvOrderAccepted   EventType = "order_accepted"   // 订单通过检查（规则 12），挂单保证金已占用
	EvOrderReduced    EventType = "order_reduced"    // 只减仓挂单被减量（规则 13）：Qty 是新的剩余数量
	EvOrderDone       EventType = "order_done"       // 订单结束：全部成交或撤销，Reason 是撤销原因
	EvTrade           EventType = "trade"            // 一笔成交。Liquidation 表示 taker 是强平单
	EvMarkPrice       EventType = "mark_price"       // 收到新的标记价格和指数价格
	EvFunding         EventType = "funding"          // 一个仓位结算资金费：Amount 为正是收、为负是付
	EvLiquidation     EventType = "liquidation"      // 强平开始：Mode、Symbol（逐仓才有）、Equity、MaintMargin
	EvPartialLiq      EventType = "partial_liq"      // 规则 16 第 2 步：分档部分强平，按破产价格下的 IOC 单
	EvFullLiq         EventType = "full_liq"         // 第 3 步：全部强平，按破产价格下的 IOC 单
	EvInsurancePayout EventType = "insurance_payout" // 第 4 步：保险基金接手，Amount 是保险基金赔付的钱
	EvADL             EventType = "adl"              // 第 5 步：自动减仓，Counterparty 是被减仓的账户，Price 是破产价格，Rank、Score 是它的排名和分数
	EvLiquidationDone EventType = "liquidation_done" // 强平结束：Reason 是 RESCUED 或 CLOSED，Amount 是转进保险基金的清算费
	EvBankruptcy      EventType = "bankruptcy"       // 穿仓（规则 15）：Amount 是保险基金补的钱，Deficit 是还没补上的窟窿；同一个缺口只发一次
	EvPosition        EventType = "position"         // 仓位变了：Size、Cost、IsolatedMargin 是变化后的值
	EvWallet          EventType = "wallet"           // 钱包变了：Wallet 是变化后的值
	EvInsurance       EventType = "insurance"        // 保险基金余额变了：Insurance 是新余额，Amount 是这条命令的变化量
)

// 强平结束的原因（EvLiquidationDone 的 Reason）。
const (
	LiquidationRescued = "RESCUED" // 部分强平以后变健康了，剩下的仓位和保证金还是用户的
	LiquidationClosed  = "CLOSED"  // 仓位全部平掉了
)

// 订单撤销的原因（EvOrderDone 的 Reason、Result.CancelReason）。为空表示用户撤单，或者 IOC、FOK、市价单的剩余部分按规则撤掉。
const (
	CancelSelfTrade   = "SELF_TRADE_PREVENTION" // 自成交保护（规则 13）
	CancelReduceOnly  = "REDUCE_ONLY"           // 仓位变小了，只减仓单超出可减的数量（规则 13）
	CancelLiquidation = "LIQUIDATION"           // 强平第 1 步撤单（规则 16）
	CancelBankruptcy  = "BANKRUPTCY"            // 穿仓的账户撤单（规则 15）
)

// OrderStatus 是订单状态。
type OrderStatus string

const (
	StatusNew             OrderStatus = "NEW"
	StatusPartiallyFilled OrderStatus = "PARTIALLY_FILLED"
	StatusFilled          OrderStatus = "FILLED"
	StatusCanceled        OrderStatus = "CANCELED"
)

// Event 是引擎的输出。所有类型共用一个结构，不同类型只填其中一部分字段，缺省的数值字段表示 0。
// (Seq, Index) 唯一确定一个事件。
//
// 一条命令的事件顺序：先是业务事件（订单、成交、资金费、强平……），然后是变化了的仓位（EvPosition，
// 按账户、交易对排序），再是变化了的钱包（EvWallet，按账户排序），最后是保险基金（EvInsurance）。
// 被拒绝的命令只产生一个 EvRejected。
type Event struct {
	Seq   uint64    `json:"seq"`
	Index int       `json:"index"`
	Time  int64     `json:"time"`
	Type  EventType `json:"type"`

	UserID uint64 `json:"user_id,omitempty"`
	Symbol string `json:"symbol,omitempty"`

	// 订单
	OrderID    uint64               `json:"order_id,omitempty"`
	Side       matching.Side        `json:"side,omitempty"`
	OrderType  matching.OrderType   `json:"order_type,omitempty"`
	TIF        matching.TimeInForce `json:"tif,omitempty"`
	Price      int64                `json:"price,omitempty"`
	Qty        int64                `json:"qty,omitempty"`
	FilledQty  int64                `json:"filled_qty,omitempty"`
	ReduceOnly bool                 `json:"reduce_only,omitempty"`
	Status     OrderStatus          `json:"status,omitempty"`
	Cmd        CommandType          `json:"cmd,omitempty"`    // 被拒绝的命令类型
	Reason     string               `json:"reason,omitempty"` // 拒绝原因、撤销原因、强平结束的原因

	// 成交
	TakerOrderID uint64        `json:"taker_order_id,omitempty"`
	TakerUserID  uint64        `json:"taker_user_id,omitempty"`
	MakerOrderID uint64        `json:"maker_order_id,omitempty"`
	MakerUserID  uint64        `json:"maker_user_id,omitempty"`
	TakerSide    matching.Side `json:"taker_side,omitempty"`
	TakerFee     int64         `json:"taker_fee,omitempty"`
	MakerFee     int64         `json:"maker_fee,omitempty"`
	Liquidation  bool          `json:"liquidation,omitempty"`

	// 仓位、钱包、金额
	Size           int64      `json:"size,omitempty"`
	Cost           int64      `json:"cost,omitempty"`
	IsolatedMargin int64      `json:"isolated_margin,omitempty"`
	Wallet         int64      `json:"wallet,omitempty"`
	Amount         int64      `json:"amount,omitempty"`
	Leverage       int64      `json:"leverage,omitempty"`
	Mode           MarginMode `json:"mode,omitempty"`

	// 价格和资金费
	MarkPrice   int64 `json:"mark_price,omitempty"`
	IndexPrice  int64 `json:"index_price,omitempty"`
	FundingRate int64 `json:"funding_rate,omitempty"`

	// 强平
	Equity          int64  `json:"equity,omitempty"`
	MaintMargin     int64  `json:"maint_margin,omitempty"`
	BankruptcyPrice int64  `json:"bankruptcy_price,omitempty"`
	Counterparty    uint64 `json:"counterparty,omitempty"`
	Deficit         int64  `json:"deficit,omitempty"`
	Insurance       int64  `json:"insurance,omitempty"`
	Rank            int    `json:"rank,omitempty"`  // ADL：被减仓的对手方在排名里是第几个，从 1 开始
	Score           int64  `json:"score,omitempty"` // ADL：对手方的排名分数 × 1e8，只用来显示（见 ADLEntry.Score）
}

// Result 是一条命令的处理结果。
type Result struct {
	Seq          uint64
	Events       []Event
	Rejected     string      // 非空表示命令被拒绝，内容是原因，状态没有任何变化
	OrderID      uint64      // 下单、撤单：订单 ID
	Status       OrderStatus // 下单、撤单：命令处理完时订单的状态
	FilledQty    int64       // 下单、撤单：订单累计成交数量
	CancelReason string      // 下单：剩余部分因为自成交保护被撤掉时是 CancelSelfTrade
}

// OpenOrder 是挂在订单簿上的订单。市价单、IOC、FOK 不会挂单，所以不会出现在这里。
type OpenOrder struct {
	ID         uint64               `json:"id"`
	UserID     uint64               `json:"user_id"`
	Symbol     string               `json:"symbol"`
	Side       matching.Side        `json:"side"`
	Type       matching.OrderType   `json:"type"`
	TIF        matching.TimeInForce `json:"tif"`
	Price      int64                `json:"price"`
	Qty        int64                `json:"qty"`       // 订单数量（只减仓单被减量时跟着减）
	Remaining  int64                `json:"remaining"` // 剩余数量；Qty − Remaining 是已经成交的数量
	ReduceOnly bool                 `json:"reduce_only,omitempty"`
	Margin     int64                `json:"margin"` // 挂单保证金（规则 9）：初始保证金 + 开仓亏损，只减仓单是 0
	// OpenLossPrice 是下单时按标记价格算好的亏损价差（tick，规则 9）：买单 max(0, 挂单价 − 标记价格)，
	// 卖单 max(0, 标记价格 − 挂单价)。之后标记价格变了也不重算，挂单保证金才能从订单本身重新算出来（不变量 4）
	OpenLossPrice int64 `json:"open_loss_price,omitempty"`
	Time          int64 `json:"time"`
}
