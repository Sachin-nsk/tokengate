package money

import "testing"

func TestString(t *testing.T) {
	for n, want := range map[NanoUSD]string{
		0: "0.000000000", 1: "0.000000001", 150_000: "0.000150000", 12 * Scale: "12.000000000", -5: "-0.000000005",
	} {
		if got := n.String(); got != want {
			t.Errorf("%d: got %q, want %q", n, got, want)
		}
	}
}

func TestParse(t *testing.T) {
	tests := []struct {
		in      string
		want    NanoUSD
		wantErr bool
	}{
		{"15", 15 * Scale, false},
		{"0.30", 300_000_000, false},
		{"0.000000001", 1, false},
		{" 3.75 ", 3_750_000_000, false},
		{"0.0000000001", 0, true},
		{"-1", 0, true},
		{"abc", 0, true},
		{"1.x", 0, true},
		{"", 0, true},
		{"99999999999", 0, true},
	}
	for _, tt := range tests {
		got, err := Parse(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("Parse(%q) = %d, %v; want %d, err %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestPerMTok(t *testing.T) {
	// $3 per MTok: 1,000 tokens cost $0.003.
	if got := PerMTok(3*Scale, 1000); got != 3_000_000 {
		t.Errorf("got %d", got)
	}
	// $0.30 per MTok: one token costs 0.3 micro-dollars = 300 nano.
	if got := PerMTok(300_000_000, 1); got != 300 {
		t.Errorf("got %d", got)
	}
	if got := PerMTok(0, 1000); got != 0 {
		t.Errorf("got %d", got)
	}
}

func TestMicroRoundsUp(t *testing.T) {
	for n, want := range map[NanoUSD]int64{0: 0, 1: 1, 1000: 1, 1001: 2, 2_500_000: 2500} {
		if got := n.Micro(); got != want {
			t.Errorf("Micro(%d) = %d, want %d", n, got, want)
		}
	}
}

func TestMarshalJSON(t *testing.T) {
	b, _ := NanoUSD(1234).MarshalJSON()
	if string(b) != "0.000001234" {
		t.Errorf("got %s", b)
	}
}
