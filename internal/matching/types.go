// Package matching 是单个交易对的撮合引擎。
//
// 撮合规则（测试用例都照着这些规则写）：
//
//  1. 价格优先、时间优先：买单出价高的先成交，卖单要价低的先成交；同一价位先到先成交。
//  2. 成交价等于 maker（簿上挂着的订单）的价格。
//  3. 新订单（taker）一直吃对手盘，直到全部成交，或者对手盘最优价不再满足它的限价。
//  4. 部分成交的 maker 保留它在队列里的位置。
//  5. 限价单没成交完的部分按 TIF 处理：GTC 挂到簿上；IOC 撤掉；
//     FOK 要么一次全部成交，要么一笔都不成交；PostOnly 如果会立即成交就整单拒绝，否则挂到簿上。
//  6. 市价单忽略 Price 和 TIF：从对手盘最优价开始吃，吃不完的部分撤掉，永远不挂单。
//  7. Place 先校验再撮合。返回错误时，订单簿必须保持原样。
//  8. 价格和数量都是整数，以最小价格单位和最小数量单位计，不用 float。
//  9. 自成交保护（STP）：taker 将要和同一个用户的挂单成交时，停止撮合，撤掉 taker 的剩余部分，
//     不管它是什么 TIF（GTC 也不挂单）；在这之前和别人的成交保留，簿上那个 maker 原样不动。
//     FOK 预先数可成交量时，数到自己的第一个挂单就停下（撮合也会停在那里），不够就整单撤销；
//     Post-only 本来就不吃单，碰不到自成交。UserID 为 0 表示不区分用户，不做这项检查。
//  10. 止损限价单（StopLimit）带触发价 StopPrice 和限价 Price：买单在最新成交价 ≥ 触发价时触发，
//     卖单在最新成交价 ≤ 触发价时触发，触发后作为 GTC 限价单进入撮合（排队的先后按触发的时刻算）。
//     没触发时不在订单簿上：不参与撮合，深度里看不到，可以撤。还没有成交价（ErrNoLastPrice）、
//     或者下单时已经满足触发条件（ErrStopWouldTrigger）都拒绝。每一笔成交都更新最新成交价并检查止损单；
//     同一笔成交触发的多个止损单，买单按触发价从低到高、卖单从高到低（价格先穿过的先触发），触发价相同的按下单先后。
//     触发的止损单排队，等当前订单撮合完再依次撮合，它们的成交又触发的止损单排到队尾（级联）。
//     每个止损单只会触发一次，所以级联一定会停。
//
// OrderBook 不需要并发安全：撮合是单线程的：所有命令由 engine 包里的一个 goroutine 顺序执行。
package matching

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Side 是买卖方向。
type Side int8

const (
	Buy Side = iota + 1
	Sell
)

// OrderType 是订单类型。
type OrderType int8

const (
	Limit     OrderType = iota + 1 // 限价单
	Market                         // 市价单
	StopLimit                      // 止损限价单：最新成交价到了触发价，才作为 GTC 限价单进入撮合（规则 10）
)

// TimeInForce 决定限价单没成交完的部分怎么处理，只对限价单有效。零值是 GTC。
type TimeInForce int8

const (
	GTC      TimeInForce = iota // 挂到簿上，直到成交或被撤单
	IOC                         // 能成交多少成交多少，剩下的立即撤掉
	FOK                         // 必须一次全部成交，否则整单撤销，不产生任何成交
	PostOnly                    // 只做 maker：会立即成交就整单拒绝（币安合约里叫 GTX）
)

// Order 是提交给撮合引擎的订单。
type Order struct {
	ID        uint64      // 订单 ID，由调用方分配
	UserID    uint64      // 下单用户，自成交保护用；0 表示不区分用户
	Side      Side        // 买或卖
	Type      OrderType   // 限价、市价或止损限价
	TIF       TimeInForce // 只对限价单有效，零值是 GTC；止损限价单只能是 GTC
	Price     int64       // 限价单、止损限价单的价格，必须大于 0；市价单忽略
	StopPrice int64       // 止损限价单的触发价，必须大于 0；其他订单忽略
	Qty       int64       // 数量，必须大于 0
}

// StopTriggered 判断最新成交价 last 是否满足止损单的触发条件：买单 last ≥ 触发价，卖单 last ≤ 触发价。
func (o Order) StopTriggered(last int64) bool {
	if o.Side == Buy {
		return last >= o.StopPrice
	}
	return last <= o.StopPrice
}

// Status 是一次 Place 调用结束时订单的状态。
type Status int8

const (
	New             Status = iota + 1 // 没有成交，整单挂在簿上
	PartiallyFilled                   // 部分成交，剩余部分挂在簿上
	Filled                            // 全部成交
	Canceled                          // 订单已结束，没成交的部分被撤掉（FilledQty 可能大于 0）：按 TIF 撤销，或者触发了自成交保护
	Untriggered                       // 止损单已接受，等待触发：不在订单簿上，不参与撮合
)

// Trade 是一笔成交。
type Trade struct {
	TakerOrderID uint64 // 新进来、主动吃单的订单
	MakerOrderID uint64 // 簿上被吃掉的订单
	TakerSide    Side   // taker 的方向
	Price        int64  // 成交价，等于 maker 的挂单价
	Qty          int64  // 成交数量
}

// Result 是 Place 的返回结果。
type Result struct {
	Status    Status
	FilledQty int64   // 这次一共成交的数量
	Trades    []Trade // 这次产生的成交，按发生顺序排列

	// SelfTradePrevented 表示剩余部分是因为自成交保护被撤掉的（这时 Status 一定是 Canceled），
	// 用来和"IOC/FOK/市价单按规则撤销"区分开。
	SelfTradePrevented bool

	// Triggered 是这次成交触发的止损单，按触发的先后排列，包括级联触发的（规则 10）。
	// 调用方先处理这个订单自己的结果，再按顺序处理它们，账本和订单簿的变化顺序就完全一致。
	Triggered []Triggered
}

// Triggered 是一个被触发的止损单和它进入撮合的结果。
type Triggered struct {
	Order  Order  // 下单时的止损单（Type 还是 StopLimit），触发后按 GTC 限价单撮合
	Result Result // 它的撮合结果。它的成交又触发的止损单不放在这里，而是接着排在外层的 Result.Triggered 里
}

// Level 是深度里的一档。
type Level struct {
	Price  int64
	Qty    int64 // 这个价位上所有订单的剩余数量之和
	Orders int   // 这个价位上的订单数
}

var (
	// ErrInvalidOrder：参数非法，比如数量不大于 0、限价单价格不大于 0、方向或类型未知。
	ErrInvalidOrder = errors.New("matching: invalid order")
	// ErrDuplicateID：簿上已经有同样 ID 的订单。
	ErrDuplicateID = errors.New("matching: duplicate order id")
	// ErrPostOnlyWouldTake：PostOnly 订单会立即成交，整单拒绝。
	ErrPostOnlyWouldTake = errors.New("matching: post-only order would take liquidity")
	// ErrOrderNotFound：要撤的订单不在簿上（可能从没下过，也可能已经成交或撤掉了）。
	ErrOrderNotFound = errors.New("matching: order not found")
	// ErrNoLastPrice：还没有任何成交，止损单无从判断有没有到触发价，拒绝。
	ErrNoLastPrice = errors.New("matching: no last trade price for stop order")
	// ErrStopWouldTrigger：下单时最新成交价已经满足触发条件，拒绝（想立即成交请下限价单）。
	ErrStopWouldTrigger = errors.New("matching: stop order would trigger immediately")
)

func (s Side) String() string {
	switch s {
	case Buy:
		return "Buy"
	case Sell:
		return "Sell"
	}
	return fmt.Sprintf("Side(%d)", int8(s))
}

func (t OrderType) String() string {
	switch t {
	case Limit:
		return "Limit"
	case Market:
		return "Market"
	case StopLimit:
		return "StopLimit"
	}
	return fmt.Sprintf("OrderType(%d)", int8(t))
}

func (t TimeInForce) String() string {
	switch t {
	case GTC:
		return "GTC"
	case IOC:
		return "IOC"
	case FOK:
		return "FOK"
	case PostOnly:
		return "PostOnly"
	}
	return fmt.Sprintf("TimeInForce(%d)", int8(t))
}

func (s Status) String() string {
	switch s {
	case New:
		return "New"
	case PartiallyFilled:
		return "PartiallyFilled"
	case Filled:
		return "Filled"
	case Canceled:
		return "Canceled"
	case Untriggered:
		return "Untriggered"
	}
	return fmt.Sprintf("Status(%d)", int8(s))
}

// ---------- JSON 编解码：命令日志、API、Kafka 消息里都用可读的字符串 ----------
//
// 未知的值编码成数字字符串，解码时也接受数字，保证任何值都能原样往返；
// 合不合法由撮合引擎去判断。

func (s Side) MarshalText() ([]byte, error) {
	switch s {
	case Buy:
		return []byte("BUY"), nil
	case Sell:
		return []byte("SELL"), nil
	}
	return []byte(strconv.Itoa(int(s))), nil
}

func (s *Side) UnmarshalText(b []byte) error {
	switch strings.ToUpper(string(b)) {
	case "BUY":
		*s = Buy
	case "SELL":
		*s = Sell
	default:
		n, err := strconv.ParseInt(string(b), 10, 8)
		if err != nil {
			return fmt.Errorf("matching: unknown side %q", b)
		}
		*s = Side(n)
	}
	return nil
}

func (t OrderType) MarshalText() ([]byte, error) {
	switch t {
	case Limit:
		return []byte("LIMIT"), nil
	case Market:
		return []byte("MARKET"), nil
	case StopLimit:
		return []byte("STOP_LIMIT"), nil
	}
	return []byte(strconv.Itoa(int(t))), nil
}

func (t *OrderType) UnmarshalText(b []byte) error {
	switch strings.ToUpper(string(b)) {
	case "LIMIT":
		*t = Limit
	case "MARKET":
		*t = Market
	case "STOP_LIMIT":
		*t = StopLimit
	default:
		n, err := strconv.ParseInt(string(b), 10, 8)
		if err != nil {
			return fmt.Errorf("matching: unknown order type %q", b)
		}
		*t = OrderType(n)
	}
	return nil
}

func (t TimeInForce) MarshalText() ([]byte, error) {
	switch t {
	case GTC:
		return []byte("GTC"), nil
	case IOC:
		return []byte("IOC"), nil
	case FOK:
		return []byte("FOK"), nil
	case PostOnly:
		return []byte("POST_ONLY"), nil
	}
	return []byte(strconv.Itoa(int(t))), nil
}

func (t *TimeInForce) UnmarshalText(b []byte) error {
	switch strings.ToUpper(string(b)) {
	case "GTC", "":
		*t = GTC
	case "IOC":
		*t = IOC
	case "FOK":
		*t = FOK
	case "POST_ONLY", "POSTONLY", "GTX":
		*t = PostOnly
	default:
		n, err := strconv.ParseInt(string(b), 10, 8)
		if err != nil {
			return fmt.Errorf("matching: unknown time in force %q", b)
		}
		*t = TimeInForce(n)
	}
	return nil
}
