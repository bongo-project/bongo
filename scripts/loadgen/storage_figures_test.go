package main

import (
	"encoding/json"
	"math"
	"testing"
)

func near(t *testing.T, name string, got *float64, want float64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = n/a, want %v", name, want)
	}
	if math.Abs(*got-want) > 1e-9*math.Max(1, math.Abs(want)) {
		t.Errorf("%s = %v, want %v", name, *got, want)
	}
}

func TestRoundUp(t *testing.T) {
	tests := []struct{ n, block, want int64 }{
		{1, 4096, 4096},
		{0, 4096, 0},
		{4096, 4096, 4096},
		{4097, 4096, 8192},
		{100, 0, 100},
		{-5, 4096, 0},
	}
	for _, tt := range tests {
		if got := roundUp(tt.n, tt.block); got != tt.want {
			t.Errorf("roundUp(%d, %d) = %d, want %d", tt.n, tt.block, got, tt.want)
		}
	}
}

func TestSavingAndRatioNeverNaN(t *testing.T) {
	if savingPercent(0, 0) != nil || savingPercent(-1, 0) != nil {
		t.Error("saving with no input must be n/a")
	}
	near(t, "saving", savingPercent(200, 50), 75)
	near(t, "growth", savingPercent(100, 110), -10)
	if ratio(5, 0) != nil || perItem(5, 0) != nil || mbPerSecond(5, 0) != nil {
		t.Error("a zero divisor must give n/a")
	}
	near(t, "ratio", ratio(300, 100), 3)
	near(t, "mb/s", mbPerSecond(2<<20, 4), 0.5)
}

func TestAccountAndMessageCost(t *testing.T) {
	base := measure{Files: 10, Dirs: 4, Apparent: 1000, Allocated: 8000}
	// 100 empty accounts: 3 files, 1 directory each, 5000 allocated each.
	empty := measure{Files: 10 + 300, Dirs: 4 + 100, Apparent: 1000 + 100*2000, Allocated: 8000 + 100*5000}
	acct := accountCost(empty, base, 100)
	if acct == nil {
		t.Fatal("no account cost")
	}
	if acct.Allocated != 5000 || acct.Apparent != 2000 || acct.Files != 3 || acct.Inodes != 4 {
		t.Fatalf("account cost = %+v", *acct)
	}
	// 100 accounts of 10 messages: each message adds 1000 allocated, 1 file
	// and each account the fixed cost above.
	shape := measure{
		Files: 10 + 300 + 1000, Dirs: 4 + 100, Apparent: 1000 + 100*2000 + 1000*700,
		Allocated: 8000 + 100*5000 + 1000*1000,
	}
	msg := messageCost(shape, base, 100, acct, 1000)
	if msg == nil {
		t.Fatal("no message cost")
	}
	if msg.Allocated != 1000 || msg.Apparent != 700 || msg.Files != 1 || msg.Inodes != 1 {
		t.Fatalf("message cost = %+v", *msg)
	}
}

func TestCostsAreNilWithoutADivisor(t *testing.T) {
	var m measure
	if accountCost(m, m, 0) != nil {
		t.Error("zero accounts must give no account cost")
	}
	acct := &unitCost{Allocated: 1}
	if messageCost(m, m, 5, acct, 0) != nil {
		t.Error("zero messages must give no message cost")
	}
	if messageCost(m, m, 5, nil, 10) != nil {
		t.Error("no account cost must give no message cost")
	}
	// The JSON of an unavailable figure is null, never NaN (which cannot be
	// encoded at all).
	f := deriveFigures(&walkResult{Classes: map[string]*measure{}}, &walkResult{Classes: map[string]*measure{}}, 0, 0, 0, nil, nil)
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"disk_per_message_bytes", "disk_per_account_bytes", "disk_to_raw_ratio", "files_per_message"} {
		if v, ok := back[k]; !ok || v != nil {
			t.Errorf("%s = %v, want null", k, v)
		}
	}
}

func TestDeriveFigures(t *testing.T) {
	mk := func(total measure, cls map[string]measure) *walkResult {
		w := &walkResult{Classes: map[string]*measure{}, Total: total}
		for k, v := range cls {
			v := v
			w.Classes[k] = &v
		}
		return w
	}
	base := mk(measure{Files: 5, Dirs: 5, Allocated: 10_000}, map[string]measure{clsPebble: {Files: 5, Dirs: 5, Allocated: 10_000}})
	empty := mk(measure{Files: 25, Dirs: 5, Allocated: 10_000 + 10*4000}, map[string]measure{
		clsPebble: {Files: 5, Dirs: 5, Allocated: 10_000 + 10*1000}, clsSQLiteUser: {Files: 20, Allocated: 10 * 3000},
	})
	acct, by := accountCosts(empty, base, 10)
	if acct == nil || acct.Allocated != 4000 {
		t.Fatalf("acct = %+v", acct)
	}
	if by[clsSQLiteUser].Allocated != 3000 || by[clsPebble].Allocated != 1000 {
		t.Fatalf("by class = %+v / %+v", by[clsSQLiteUser], by[clsPebble])
	}
	shape := mk(measure{Files: 25 + 100, Dirs: 5, Allocated: 10_000 + 10*4000 + 100*2000}, map[string]measure{
		clsPebble: {Files: 5, Dirs: 5, Allocated: 10_000 + 10*1000 + 100*500}, clsSQLiteUser: {Files: 20, Allocated: 10*3000 + 100*100},
		clsBlobs: {Files: 100, Allocated: 100 * 1400},
	})
	f := deriveFigures(shape, base, 10, 100, 100*1000, acct, by)
	if f.DiskTotal != 40_000+200_000 {
		t.Errorf("disk total = %d", f.DiskTotal)
	}
	near(t, "per message", f.DiskPerMessage, 2400)
	near(t, "per account", f.DiskPerAccount, 24_000)
	near(t, "ratio", f.RatioToRaw, 2.4)
	near(t, "files per message", f.FilesPerMessage, 1.2)
	if f.Marginal == nil || f.Marginal.Allocated != 2000 {
		t.Fatalf("marginal = %+v", f.Marginal)
	}
	if got := f.MarginalByClass[clsPebble]; got == nil || got.Allocated != 500 {
		t.Errorf("pebble marginal = %+v", got)
	}
	if got := f.MarginalByClass[clsBlobs]; got == nil || got.Allocated != 1400 {
		t.Errorf("blob marginal = %+v", got)
	}
}
