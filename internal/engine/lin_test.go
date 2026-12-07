package engine_test

import (
	"sort"
)

// hop is one operation on a single register for the linearizability checker.
type hop struct {
	kind     byte // 'w' or 'r'
	val      string
	call     int64
	ret      int64
	optional bool // a write whose outcome is unknown: may take effect or not
}

const inf = int64(1) << 62

// linearizable decides whether the history of one register is linearizable,
// using the Wing & Gong search with memoisation. Linearizability is local, so
// a multi-register store is linearizable iff every register's history is.
func linearizable(ops []hop) bool {
	if len(ops) > 62 {
		panic("history too large for bitmask checker")
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].call < ops[j].call })
	n := len(ops)
	type key struct {
		mask  uint64
		state int
	}
	memo := map[key]bool{}
	var rec func(mask uint64, state int) bool
	rec = func(mask uint64, state int) bool {
		// All remaining ops optional? Then they can simply never take effect.
		allOptional := true
		for i := 0; i < n; i++ {
			if mask&(1<<i) == 0 && !ops[i].optional {
				allOptional = false
				break
			}
		}
		if allOptional {
			return true
		}
		k := key{mask, state}
		if v, ok := memo[k]; ok {
			return v
		}
		// Earliest return among remaining non-optional ops bounds who can go next.
		minRet := inf
		for i := 0; i < n; i++ {
			if mask&(1<<i) == 0 && ops[i].ret < minRet {
				minRet = ops[i].ret
			}
		}
		res := false
		for i := 0; i < n && !res; i++ {
			if mask&(1<<i) != 0 || ops[i].call > minRet {
				continue
			}
			cur := ""
			if state >= 0 {
				cur = ops[state].val
			}
			if ops[i].kind == 'w' {
				res = rec(mask|1<<i, i)
			} else if ops[i].val == cur {
				res = rec(mask|1<<i, state)
			}
		}
		memo[k] = res
		return res
	}
	return rec(0, -1)
}
