package fx

import (
	"testing"
	"time"
)

func day(s string) time.Time {
	d, _ := time.Parse(time.DateOnly, s)
	return d
}

func table(t *testing.T) *Table {
	t.Helper()
	tb, err := New(File{Version: "t", Rates: []Rate{
		{Date: "2026-11-02", Currency: "INR", PerUSD: "84.00", Revision: 1},
		{Date: "2026-11-02", Currency: "INR", PerUSD: "84.50", Revision: 2}, // correction
		{Date: "2026-11-04", Currency: "inr", PerUSD: "85", Revision: 1},
		{Date: "2026-11-02", Currency: "EUR", PerUSD: "0.8", Revision: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return tb
}

func TestPerUSDUsesLatestEarlierRate(t *testing.T) {
	tb := table(t)
	tests := []struct {
		cur, date, want string
		wantErr         bool
	}{
		{"USD", "2000-01-01", "1", false},
		{"INR", "2026-11-02", "169/2", false}, // revision 2 wins
		{"INR", "2026-11-03", "169/2", false}, // gap: latest earlier, not latest overall
		{"INR", "2026-11-04", "85", false},
		{"INR", "2027-01-01", "85", false},
		{"INR", "2026-11-01", "", true}, // before the first rate
		{"GBP", "2026-11-04", "", true},
	}
	for _, tt := range tests {
		got, err := tb.PerUSD(tt.cur, day(tt.date))
		if (err != nil) != tt.wantErr {
			t.Errorf("%s %s: err %v", tt.cur, tt.date, err)
			continue
		}
		if err == nil && got.RatString() != tt.want {
			t.Errorf("%s %s: got %s want %s", tt.cur, tt.date, got.RatString(), tt.want)
		}
	}
}

func TestToUSD(t *testing.T) {
	tb := table(t)
	// 169 INR at 84.50 = 2 USD exactly.
	got, err := tb.ToUSD("169", "INR", day("2026-11-03"))
	if err != nil || got != 2_000_000_000 {
		t.Fatalf("got %d, %v", got, err)
	}
	// 1 EUR at 0.8 per USD = 1.25 USD.
	if got, _ := tb.ToUSD("1", "EUR", day("2026-11-05")); got != 1_250_000_000 {
		t.Fatalf("EUR got %d", got)
	}
	if _, err := tb.ToUSD("-1", "USD", day("2026-11-05")); err == nil {
		t.Fatal("negative amount accepted")
	}
}

func TestNewRejectsBadRates(t *testing.T) {
	for name, r := range map[string][]Rate{
		"usd":       {{Date: "2026-11-02", Currency: "USD", PerUSD: "1", Revision: 1}},
		"zero":      {{Date: "2026-11-02", Currency: "INR", PerUSD: "0", Revision: 1}},
		"bad date":  {{Date: "02/11/2026", Currency: "INR", PerUSD: "84", Revision: 1}},
		"duplicate": {{Date: "2026-11-02", Currency: "INR", PerUSD: "84", Revision: 1}, {Date: "2026-11-02", Currency: "INR", PerUSD: "85", Revision: 1}},
	} {
		if _, err := New(File{Rates: r}); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
