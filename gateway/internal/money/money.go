// Package money represents US dollar amounts as integer nano-dollars (1e-9 USD), matching
// ClickHouse Decimal(18,9). Money is never a float (ADR 0008).
package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// NanoUSD is an amount in billionths of a US dollar.
type NanoUSD int64

// Scale is the number of NanoUSD in one dollar.
const Scale = 1_000_000_000

// String formats the amount as a decimal with nine fractional digits, e.g. "0.000150000".
func (n NanoUSD) String() string {
	neg := n < 0
	u := uint64(n)
	if neg {
		u = uint64(-n)
	}
	s := fmt.Sprintf("%d.%09d", u/Scale, u%Scale)
	if neg {
		return "-" + s
	}
	return s
}

// MarshalJSON writes the amount as an exact JSON number.
func (n NanoUSD) MarshalJSON() ([]byte, error) { return []byte(n.String()), nil }

// Micro returns the amount in micro-dollars, rounded up so budgets never under-count.
func (n NanoUSD) Micro() int64 {
	if n <= 0 {
		return int64(n) / 1000
	}
	return (int64(n) + 999) / 1000
}

// Parse reads a non-negative decimal string with at most nine fractional digits, such as
// "15" or "0.30". It is used for prices and budgets in configuration files.
func Parse(s string) (NanoUSD, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("invalid amount %q", s)
	}
	whole, frac, _ := strings.Cut(s, ".")
	if len(frac) > 9 {
		return 0, fmt.Errorf("amount %q: more than 9 decimal places", s)
	}
	w, err := strconv.ParseUint(whole, 10, 63)
	if err != nil {
		return 0, fmt.Errorf("invalid amount %q", s)
	}
	var f uint64
	if frac != "" {
		if f, err = strconv.ParseUint(frac+strings.Repeat("0", 9-len(frac)), 10, 63); err != nil {
			return 0, fmt.Errorf("invalid amount %q", s)
		}
	}
	if w > (1<<63-1-f)/Scale {
		return 0, errors.New("amount out of range")
	}
	return NanoUSD(w*Scale + f), nil
}

// PerMTok converts a price per million tokens into the exact price of n tokens.
// Prices per million tokens in nano-dollars divide exactly for any realistic price,
// but the division rounds half up to stay deterministic.
func PerMTok(pricePerMTok NanoUSD, tokens int64) NanoUSD {
	if tokens == 0 || pricePerMTok == 0 {
		return 0
	}
	return NanoUSD((int64(pricePerMTok)*tokens + 500_000) / 1_000_000)
}
