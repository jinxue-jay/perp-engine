package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/jinxue-jay/perp-engine/internal/matching"
)

// Snapshot 是引擎在某条命令之后的完整状态（设计.md 第 11 节）。
//
// 所有切片都排好了序（账户按 ID、交易对按名字、订单按 ID），map 在 JSON 里按 key 排序，
// 所以同样的状态一定序列化成同样的字节，可以直接拿来算哈希。没有内容的账户、和默认值一样的仓位设置不导出：
// 它们是"查一下就顺手建出来"的，有没有都不影响任何结果，导出了反而会让哈希依赖查询的历史。
type Snapshot struct {
	Seq         uint64 `json:"seq"`
	Time        int64  `json:"time"`
	RiskChecked bool   `json:"risk_checked,omitempty"` // 上一条命令是不是跑过强平检查（决定不变量 5、6 要不要查）
	NextOrderID uint64 `json:"next_order_id"`
	Insurance   int64  `json:"insurance"`
	Fees        int64  `json:"fees"`
	Deposited   int64  `json:"deposited"`
	Withdrawn   int64  `json:"withdrawn"`

	Markets  []MarketState       `json:"markets"`
	Accounts []AccountState      `json:"accounts"`
	Orders   []OpenOrder         `json:"orders"`
	Books    map[string][]uint64 `json:"books"` // 每个交易对按撮合优先级排好的挂单 ID：按这个顺序重新挂，排队顺序就一模一样
}

// MarketState 是一个交易对的价格状态。
type MarketState struct {
	Symbol      string `json:"symbol"`
	MarkPrice   int64  `json:"mark_price"`
	IndexPrice  int64  `json:"index_price"`
	LastTrade   int64  `json:"last_trade"`
	FundingRate int64  `json:"funding_rate"`
	FundingTime int64  `json:"funding_time"`
}

// AccountState 是一个账户。
type AccountState struct {
	UserID          uint64          `json:"user_id"`
	Wallet          int64           `json:"wallet"`
	OrderMargin     int64           `json:"order_margin"`
	ReportedDeficit int64           `json:"reported_deficit,omitempty"` // 上一个穿仓事件报出去的缺口（规则 15）
	Positions       []PositionState `json:"positions,omitempty"`
}

// PositionState 是账户在一个交易对上的设置和仓位。
type PositionState struct {
	Symbol         string     `json:"symbol"`
	Leverage       int64      `json:"leverage"`
	Mode           MarginMode `json:"mode"`
	Size           int64      `json:"size"`
	Cost           int64      `json:"cost"`
	IsolatedMargin int64      `json:"isolated_margin"`
}

// Snapshot 导出当前状态。
func (e *Engine) Snapshot() *Snapshot {
	s := &Snapshot{
		Seq: e.lastSeq, Time: e.lastTime, RiskChecked: e.riskChecked, NextOrderID: e.nextOrderID,
		Insurance: e.insurance, Fees: e.fees, Deposited: e.deposited, Withdrawn: e.withdrawn,
		Books: make(map[string][]uint64),
	}
	for _, name := range e.names {
		m := e.markets[name]
		s.Markets = append(s.Markets, MarketState{Symbol: name, MarkPrice: m.mark, IndexPrice: m.index,
			LastTrade: m.lastTrade, FundingRate: m.fundingRate, FundingTime: m.fundingTime})
		var ids []uint64
		for _, o := range m.book.RestingOrders() {
			ids = append(ids, o.ID)
		}
		if len(ids) > 0 {
			s.Books[name] = ids
		}
	}
	for _, id := range e.accountIDs() {
		a := e.accounts[id]
		as := AccountState{UserID: id, Wallet: a.wallet, OrderMargin: a.orderMargin, ReportedDeficit: a.reportedDeficit}
		for _, sym := range slices.Sorted(maps.Keys(a.positions)) {
			p := a.positions[sym]
			if p.size == 0 && p.isoMargin == 0 && p.leverage == DefaultLeverage && p.mode == Cross {
				continue
			}
			as.Positions = append(as.Positions, PositionState{Symbol: sym, Leverage: p.leverage, Mode: p.mode,
				Size: p.size, Cost: p.cost, IsolatedMargin: p.isoMargin})
		}
		if as.Wallet != 0 || as.OrderMargin != 0 || as.ReportedDeficit != 0 || len(as.Positions) > 0 || len(a.orders) > 0 {
			s.Accounts = append(s.Accounts, as)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(e.orders)) {
		s.Orders = append(s.Orders, *e.orders[id])
	}
	return s
}

// Restore 从快照重建引擎，然后做一次全量对账确认数据一致。symbols 必须和导出快照的引擎一样。
func Restore(symbols []SymbolConfig, s *Snapshot) (*Engine, error) {
	e := New(symbols)
	e.lastSeq, e.lastTime, e.riskChecked, e.nextOrderID = s.Seq, s.Time, s.RiskChecked, s.NextOrderID
	e.insurance, e.fees, e.deposited, e.withdrawn = s.Insurance, s.Fees, s.Deposited, s.Withdrawn
	for _, ms := range s.Markets {
		m := e.markets[ms.Symbol]
		if m == nil {
			return nil, fmt.Errorf("engine: 快照里有未配置的交易对 %q", ms.Symbol)
		}
		m.mark, m.index, m.lastTrade = ms.MarkPrice, ms.IndexPrice, ms.LastTrade
		m.fundingRate, m.fundingTime = ms.FundingRate, ms.FundingTime
		m.book.SetLastPrice(ms.LastTrade) // 只影响止损单，这里用不到，恢复上也无妨
	}
	for _, as := range s.Accounts {
		if e.accounts[as.UserID] != nil {
			return nil, fmt.Errorf("engine: 快照里账户 %d 重复了", as.UserID)
		}
		a := e.account(as.UserID)
		a.wallet, a.orderMargin, a.reportedDeficit = as.Wallet, as.OrderMargin, as.ReportedDeficit
		for _, ps := range as.Positions {
			if e.markets[ps.Symbol] == nil {
				return nil, fmt.Errorf("engine: 快照里有未配置的交易对 %q", ps.Symbol)
			}
			a.positions[ps.Symbol] = &position{symbol: ps.Symbol, leverage: ps.Leverage, mode: ps.Mode,
				size: ps.Size, cost: ps.Cost, isoMargin: ps.IsolatedMargin}
		}
	}
	for _, o := range s.Orders {
		a := e.accounts[o.UserID]
		if a == nil {
			return nil, fmt.Errorf("engine: 快照里订单 %d 的账户 %d 不存在", o.ID, o.UserID)
		}
		e.orders[o.ID] = &o
		a.orders[o.ID] = &o
	}
	for _, name := range slices.Sorted(maps.Keys(s.Books)) {
		m := e.markets[name]
		if m == nil {
			return nil, fmt.Errorf("engine: 快照里有未配置的交易对 %q", name)
		}
		for _, id := range s.Books[name] {
			o := e.orders[id]
			if o == nil || o.Symbol != name {
				return nil, fmt.Errorf("engine: 快照里 %s 的挂单 %d 不在订单表里", name, id)
			}
			r, err := m.book.Place(matching.Order{ID: o.ID, UserID: o.UserID, Side: o.Side, Type: matching.Limit,
				TIF: matching.GTC, Price: o.Price, Qty: o.Remaining})
			if err != nil || r.Status != matching.New {
				return nil, fmt.Errorf("engine: 快照里的挂单 %d 无法原样恢复（%v）", id, err)
			}
		}
	}
	if err := e.CheckInvariants(); err != nil {
		return nil, fmt.Errorf("engine: 快照数据不一致：%w", err)
	}
	return e, nil
}

// StateHash 返回当前状态的哈希（快照 JSON 的 SHA-256）。两个引擎哈希相同，说明状态完全一致。
func (e *Engine) StateHash() string {
	data, err := json.Marshal(e.Snapshot())
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
