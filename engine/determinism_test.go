package engine

import (
	"encoding/json"
	"reflect"
	"testing"
)

// 第 11 节：同样的命令序列一定得到同样的状态。
//
// 先用随机生成器跑一遍，记下每条命令、每一步的状态哈希和事件；然后：
//  1. 在新引擎上把同样的命令重放两遍，每一步的哈希和事件都要一模一样。Go 每次遍历 map 的顺序都是随机的，
//     哪里不小心依赖了 map 的遍历顺序，重放几遍就会对不上；
//  2. 跑到一半时的快照（序列化成 JSON 再读回来）恢复出一个引擎，继续执行后一半的命令，
//     每一步的哈希和事件都要和不恢复的那条路完全一样。
func TestDeterminism_ReplayAndSnapshotRestore(t *testing.T) {
	n := 6_000
	if testing.Short() {
		n = 1_500
	}
	s := newSim(t, 42)
	hashes := make([]string, n)
	events := make([][]Event, n)
	var mid []byte
	for i := range n {
		res := s.step()
		hashes[i], events[i] = s.h.e.StateHash(), res.Events
		if i == n/2 {
			var err error
			if mid, err = json.Marshal(s.h.e.Snapshot()); err != nil {
				t.Fatal(err)
			}
		}
	}

	for round := 1; round <= 2; round++ {
		e := New(DefaultSymbols())
		for i, cmd := range s.cmds {
			res := e.Apply(cmd)
			if e.StateHash() != hashes[i] || !reflect.DeepEqual(res.Events, events[i]) {
				t.Fatalf("第 %d 遍重放：第 %d 条命令 %+v 之后状态或事件不一样", round, i, cmd)
			}
		}
	}

	var snap Snapshot
	if err := json.Unmarshal(mid, &snap); err != nil {
		t.Fatal(err)
	}
	e, err := Restore(DefaultSymbols(), &snap)
	if err != nil {
		t.Fatal(err)
	}
	if e.StateHash() != hashes[n/2] {
		t.Fatal("快照恢复以后哈希变了")
	}
	for i := n/2 + 1; i < n; i++ {
		res := e.Apply(s.cmds[i])
		if err := e.CheckInvariants(); err != nil {
			t.Fatalf("恢复以后第 %d 条命令之后对账失败：%v", i, err)
		}
		if e.StateHash() != hashes[i] || !reflect.DeepEqual(res.Events, events[i]) {
			t.Fatalf("恢复以后第 %d 条命令 %+v 的状态或事件和不恢复的那条路不一样", i, s.cmds[i])
		}
	}
}

// 快照里不导出空账户和默认设置：查询顺手建出来的空记录不影响哈希。
func TestDeterminism_HashIgnoresEmptyRecords(t *testing.T) {
	a, b := newMarket(t), newMarket(t)
	a.setLeverage(alice, BTC, 20)                               // 默认值：等于什么都没改（但会建出账户和仓位记录）
	a.apply(Command{Type: CmdWithdraw, UserID: bob, Amount: 1}) // 被拒绝
	b.apply(Command{Type: "noop"})                              // 被拒绝，只是为了让两边的 Seq 一样
	b.apply(Command{Type: "noop"})
	if a.e.StateHash() != b.e.StateHash() {
		t.Error("只建出了空记录，哈希不应该变")
	}
}

// Seq 必须连续：跳号说明命令丢了，直接 panic。
func TestApplyPanicsOnSeqGap(t *testing.T) {
	e := New(DefaultSymbols())
	defer func() {
		if recover() == nil {
			t.Error("Seq 跳号应该 panic")
		}
	}()
	e.Apply(Command{Seq: 2, Type: CmdDeposit, UserID: alice, Amount: 1})
}
