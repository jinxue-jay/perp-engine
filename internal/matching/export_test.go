package matching

// 这个文件只在 go test 时编译（文件名以 _test.go 结尾），把价位的两种实现交给外部测试包 matching_test：
// 规格测试、随机测试、压测都在每一种实现上跑一遍。对外的 API 里只有 NewOrderBook，看不到这些。

// LevelImpl 是价位的一种实现。
type LevelImpl struct {
	Name string            // "slice" 或 "skiplist"
	New  func() *OrderBook // 用这种实现创建一个空的订单簿
}

// LevelImpls 是所有价位实现。
var LevelImpls = []LevelImpl{
	{sliceLevels.String(), func() *OrderBook { return newOrderBook(sliceLevels) }},
	{skipListLevels.String(), func() *OrderBook { return newOrderBook(skipListLevels) }},
}

// DefaultLevels 是 NewOrderBook 用的价位实现的名字。
var DefaultLevels = defaultLevels.String()
