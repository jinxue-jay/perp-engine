package sim

// 事件流：强平的每一步、ADL、穿仓、资金费结算、场景注入……翻译成中文，放进一个有上限的环形缓冲。
//
// 环形缓冲只有模拟的 goroutine 读写：每一步结束时 State 把它复制一份放进快照，HTTP 处理函数读的是那份复制，
// 所以这里不需要锁（"单写者"：谁也不和模拟共享可变的数据，见 live.go）。

// 事件的种类，网页按它上色。
const (
	KindScenario    = "scenario"    // 场景注入，以及场景的进展（做市商撤单、恢复报价、这次暴跌的汇总……）
	KindLiquidation = "liquidation" // 一次强平：Lines 里是规则 16 的每一步
	KindBankruptcy  = "bankruptcy"  // 穿仓：没有仓位了钱包还是负的，保险基金补（规则 15）
	KindFunding     = "funding"     // 资金费结算（规则 14）
	KindIndex       = "index"       // 指数价格的过滤：某个来源报错价被丢掉
	KindInfo        = "info"        // 其他：开始模拟、重新充值再进场、恐慌平仓……
	KindError       = "error"       // 对账失败，模拟停下（正常情况下不会出现）
)

// EventCapacity 是环形缓冲的容量：只留最近这么多条，更早的被挤掉。
const EventCapacity = 200

// Event 是事件流里的一条。
type Event struct {
	Seq   uint64   `json:"seq"`  // 从 1 开始递增，网页用它判断哪些是新来的
	Time  int64    `json:"time"` // 模拟时间，毫秒（UTC）
	Kind  string   `json:"kind"`
	Text  string   `json:"text"`
	Lines []string `json:"lines,omitempty"` // 细节：强平的每一步、每个账户付了多少资金费……
	Tags  []string `json:"tags,omitempty"`  // 小标签：部分强平、保险基金赔付、ADL……
}

// ring 是固定容量的环形缓冲。加进去的 Event 以后不再修改（Lines、Tags 也不改），
// 所以复制出去的快照可以和缓冲共用这些切片的底层数组。
type ring struct {
	buf  []Event
	next int    // 下一条写在 buf 的哪个位置
	n    int    // 现在有几条，最多 len(buf)
	seq  uint64 // 最近一条的序号
}

func newRing(capacity int) ring { return ring{buf: make([]Event, capacity)} }

// add 加一条事件，编上序号；满了就覆盖最旧的那条。
func (r *ring) add(ev Event) {
	r.seq++
	ev.Seq = r.seq
	r.buf[r.next] = ev
	r.next = (r.next + 1) % len(r.buf)
	r.n = min(r.n+1, len(r.buf))
}

// list 按从旧到新的顺序复制出所有事件。返回的切片是新分配的，之后 add 覆盖缓冲也不会影响它。
func (r *ring) list() []Event {
	out := make([]Event, 0, r.n)
	start := (r.next - r.n + len(r.buf)) % len(r.buf)
	for i := range r.n {
		out = append(out, r.buf[(start+i)%len(r.buf)])
	}
	return out
}
