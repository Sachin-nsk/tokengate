// Package fx converts configured amounts in other currencies to USD (ADR 0008). Rates are
// exact decimals; a date without a rate uses the latest earlier one.
package fx

import (
	"fmt"
	"math/big"
	"os"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/sachin-nsk/tokengate/gateway/internal/money"
)

// File is deploy/fx.yaml: pinned daily rates, append-only by (date, currency, revision).
type File struct {
	Version string `yaml:"version"`
	Source  string `yaml:"source"`
	Rates   []Rate `yaml:"rates"`
}

// Rate is the number of currency units one US dollar buys on a date.
type Rate struct {
	Date     string `yaml:"date"` // YYYY-MM-DD
	Currency string `yaml:"currency"`
	PerUSD   string `yaml:"per_usd"`
	Revision int    `yaml:"revision"`
}

// Table answers conversions. The zero value knows only USD.
type Table struct {
	Version string
	byCur   map[string][]dated // sorted by date
}

type dated struct {
	date   time.Time
	perUSD *big.Rat
}

// Load reads and validates an FX file. For each (date, currency) the highest revision wins.
func Load(path string) (*Table, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f File
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	t, err := New(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// New builds a table from parsed rates.
func New(f File) (*Table, error) {
	type key struct{ date, cur string }
	best := map[key]Rate{}
	for _, r := range f.Rates {
		r.Currency = strings.ToUpper(r.Currency)
		if r.Currency == "USD" {
			return nil, fmt.Errorf("rate for USD is implicit (1) and must not be listed")
		}
		k := key{r.Date, r.Currency}
		if prev, ok := best[k]; ok && prev.Revision == r.Revision {
			return nil, fmt.Errorf("%s %s: duplicate revision %d", r.Date, r.Currency, r.Revision)
		}
		if prev, ok := best[k]; !ok || r.Revision > prev.Revision {
			best[k] = r
		}
	}
	t := &Table{Version: f.Version, byCur: map[string][]dated{}}
	for k, r := range best {
		d, err := time.Parse(time.DateOnly, r.Date)
		if err != nil {
			return nil, fmt.Errorf("rate %s %s: bad date", r.Date, r.Currency)
		}
		v, ok := new(big.Rat).SetString(r.PerUSD)
		if !ok || v.Sign() <= 0 {
			return nil, fmt.Errorf("rate %s %s: per_usd must be a positive decimal", r.Date, r.Currency)
		}
		t.byCur[k.cur] = append(t.byCur[k.cur], dated{d, v})
	}
	for _, ds := range t.byCur {
		sort.Slice(ds, func(i, j int) bool { return ds[i].date.Before(ds[j].date) })
	}
	return t, nil
}

// PerUSD returns the rate in effect on day: the rate for that date or the latest earlier
// one, never a later one.
func (t *Table) PerUSD(currency string, day time.Time) (*big.Rat, error) {
	currency = strings.ToUpper(currency)
	if currency == "USD" {
		return big.NewRat(1, 1), nil
	}
	ds := t.byCur[currency]
	i := sort.Search(len(ds), func(i int) bool { return ds[i].date.After(day) })
	if i == 0 {
		return nil, fmt.Errorf("no %s rate on or before %s", currency, day.Format(time.DateOnly))
	}
	return ds[i-1].perUSD, nil
}

// ToUSD converts a decimal amount in currency to nano-USD at the rate in effect on day,
// rounding half up.
func (t *Table) ToUSD(amount, currency string, day time.Time) (money.NanoUSD, error) {
	a, ok := new(big.Rat).SetString(strings.TrimSpace(amount))
	if !ok || a.Sign() < 0 {
		return 0, fmt.Errorf("invalid amount %q", amount)
	}
	rate, err := t.PerUSD(currency, day)
	if err != nil {
		return 0, err
	}
	usd := new(big.Rat).Quo(a, rate)
	nano := new(big.Rat).Mul(usd, big.NewRat(money.Scale, 1))
	// round half up: floor(x + 1/2)
	nano.Add(nano, big.NewRat(1, 2))
	q := new(big.Int).Quo(nano.Num(), nano.Denom())
	if !q.IsInt64() {
		return 0, fmt.Errorf("amount %q out of range", amount)
	}
	return money.NanoUSD(q.Int64()), nil
}
