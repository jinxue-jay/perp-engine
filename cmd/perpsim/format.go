package main

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// 打印用的格式化。全部整数运算，不经过浮点数：同样的数字在任何机器上都打印成同样的字符串。

// decimal 把 v 当成有 d 位小数的定点数，加上千分位：decimal(123456789, 2) == "1,234,567.89"。
func decimal(v int64, d int) string {
	neg := v < 0
	u := uint64(v)
	if neg {
		u = uint64(-(v + 1)) + 1 // MinInt64 取反会溢出，这样写不会
	}
	p := uint64(1)
	for range d {
		p *= 10
	}
	s := group(strconv.FormatUint(u/p, 10))
	if d > 0 {
		frac := strconv.FormatUint(u%p, 10)
		s += "." + strings.Repeat("0", d-len(frac)) + frac
	}
	if neg {
		s = "-" + s
	}
	return s
}

// group 给整数部分加千分位逗号。
func group(digits string) string {
	if len(digits) <= 3 {
		return digits
	}
	var b strings.Builder
	head := len(digits) % 3
	if head > 0 {
		b.WriteString(digits[:head])
	}
	for i := head; i < len(digits); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}

// trim 去掉小数末尾的 0，至少留 keep 位小数。
func trim(s string, keep int) string {
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return s
	}
	end := len(s)
	for end > dot+1+keep && s[end-1] == '0' {
		end--
	}
	return strings.TrimSuffix(s[:end], ".")
}

// usdt 格式化金额（1e-6 USDT）：至少两位小数，后面的 0 去掉，997_500_000 → "997.50"，3 → "0.000003"。
func usdt(x int64) string { return trim(decimal(x, 6), 2) }

// signed 是带正负号的金额：+12.50、-3.20。
func signed(x int64) string {
	if x > 0 {
		return "+" + usdt(x)
	}
	return usdt(x)
}

// pct 格式化比率（1e-8）为百分数：10_000 → "0.01%"，48_700 → "0.0487%"。1% = 10^6 个 1e-8。
func pct(r int64) string { return trim(decimal(r, 6), 2) + "%" }

// score 格式化 ADL 分数（× 1e8），四舍五入到四位小数；正无穷打印成 ∞。
func score(x int64) string {
	if x == math.MaxInt64 {
		return "∞"
	}
	half := int64(5_000)
	if x < 0 {
		half = -half
	}
	return decimal((x+half)/10_000, 4)
}

// clock 把毫秒时间打印成 UTC 的时分秒。
func clock(ms int64) string { return time.UnixMilli(ms).UTC().Format("15:04:05") }

// at 返回 2026-11-08 这一天 UTC h:m:s 的毫秒时间。场景都在这一天里。
func at(h, m, s int) int64 { return time.Date(2026, 11, 8, h, m, s, 0, time.UTC).UnixMilli() }
