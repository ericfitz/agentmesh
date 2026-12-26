// Package tasks holds the task lists of channels of kind tasks.
package tasks

import (
	"math/big"
	"strings"
)

// A rank is read as a base-62 fraction whose digits are in byte order, so
// ranks of different values compare the same as strings and as numbers.
const (
	digits  = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	headLen = 8  // the characters an append or a prepend steps by one
	maxRank = 64 // bytes (task-31)
)

var base = big.NewInt(int64(len(digits)))

// Between returns a rank strictly between lo and hi in byte order ("" is no
// bound), of ASCII digits and letters, at most 64 bytes. ok is false when none is left.
//
// shortcut: siblings are never re-ranked, so the caller answers conflict when
// ok is false (task-31); re-rank the sibling group when a list reaches that.
func Between(lo, hi string) (rank string, ok bool) {
	switch {
	case lo == "" && hi == "": // the middle head, so both ends have room
		return "V" + strings.Repeat("0", headLen-1), true
	case hi == "":
		n := number(lo, headLen)
		if n.Add(n, big.NewInt(1)).Cmp(power(headLen)) < 0 {
			return text(n, headLen), true
		}
	case lo == "":
		// A step never reaches zero, below which there is almost no room.
		if n := number(hi, headLen); n.Sub(n, big.NewInt(1)).Sign() > 0 {
			return text(n, headLen), true
		}
	}
	// The midpoint, one digit longer when the bounds are adjacent.
	for width := max(len(lo), len(hi), 1); width <= maxRank; width++ {
		a, b := number(lo, width), number(hi, width)
		if hi == "" {
			b = power(width)
		}
		switch gap := new(big.Int).Sub(b, a); {
		case gap.Sign() <= 0:
			return "", false
		case gap.Cmp(big.NewInt(1)) > 0:
			return text(a.Add(a, gap.Rsh(gap, 1)), width), true
		}
	}
	return "", false
}

// number is the first width digits of rank, padded with zeros.
func number(rank string, width int) *big.Int {
	n := new(big.Int)
	for i := range width {
		n.Mul(n, base)
		if i < len(rank) {
			n.Add(n, big.NewInt(int64(strings.IndexByte(digits, rank[i]))))
		}
	}
	return n
}

// text writes n as width digits.
func text(n *big.Int, width int) string {
	out, n, digit := make([]byte, width), new(big.Int).Set(n), new(big.Int)
	for i := width - 1; i >= 0; i-- {
		n.DivMod(n, base, digit)
		out[i] = digits[digit.Int64()]
	}
	return string(out)
}

func power(width int) *big.Int {
	return new(big.Int).Exp(base, big.NewInt(int64(width)), nil)
}
