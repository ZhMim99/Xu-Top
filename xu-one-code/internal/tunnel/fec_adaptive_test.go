package tunnel

import "testing"

func TestFECDesiredLimitThresholds(t *testing.T) {
	cases := []struct {
		loss float64
		max  int
		want int
	}{
		{0.0, 3, 0},
		{0.004, 3, 0},
		{0.0079, 3, 0},
		{0.008, 3, 1},
		{0.014, 3, 1},
		{0.015, 3, 2},
		{0.034, 3, 2},
		{0.035, 3, 3},
		{0.10, 3, 3},
		{0.0, 1, 0},
		{0.010, 1, 1},
		{0.02, 1, 1},
		{0.0, 0, 0},
	}
	for _, c := range cases {
		if got := fecDesiredLimit(c.loss, c.max); got != c.want {
			t.Errorf("fecDesiredLimit(%v, %d) = %d, want %d", c.loss, c.max, got, c.want)
		}
	}
}

func TestFECIntervalLossReorderTolerant(t *testing.T) {
	// Clean traffic: expected and received grow together, no missing bytes.
	ratio, activity, reset := fecIntervalLoss(0, 0, 0, 5000)
	if reset || activity != 5000 || ratio != 0 {
		t.Fatalf("clean interval: ratio=%v activity=%d reset=%t", ratio, activity, reset)
	}
	// Reordered packet: missing temporarily rises, then a late packet fills
	// the hole. Missing growth is real only for the interval in which the
	// hole persists; filling it must not count negative loss nor reset.
	ratio, activity, reset = fecIntervalLoss(0, 0, 100, 4900)
	if reset || activity != 5000 || ratio < 0.019 || ratio > 0.021 {
		t.Fatalf("transient gap: ratio=%v activity=%d reset=%t", ratio, activity, reset)
	}
	ratio, activity, reset = fecIntervalLoss(100, 4900, 0, 5000)
	if reset || activity != 0 || ratio != 0 {
		t.Fatalf("reorder fill: ratio=%v activity=%d reset=%t", ratio, activity, reset)
	}
	// Actual loss stays missing across samples and raises the ratio.
	ratio, activity, reset = fecIntervalLoss(0, 0, 200, 9800)
	if reset || activity != 10000 || ratio < 0.019 || ratio > 0.021 {
		t.Fatalf("loss interval: ratio=%v activity=%d reset=%t", ratio, activity, reset)
	}
	ratio, activity, reset = fecIntervalLoss(200, 9800, 400, 19600)
	if reset || activity != 10000 || ratio < 0.019 || ratio > 0.021 {
		t.Fatalf("continued loss: ratio=%v activity=%d reset=%t", ratio, activity, reset)
	}
	// Peer reset (new handshake) must not be misread as huge loss.
	_, _, reset = fecIntervalLoss(200, 9800, 0, 0)
	if !reset {
		t.Fatal("peer reset not detected")
	}
}

func TestAutoFECEnabledDefault(t *testing.T) {
	if !autoFECEnabled(nil) {
		t.Fatal("omitted auto_fec must default to enabled")
	}
	f := false
	if autoFECEnabled(&f) {
		t.Fatal("explicit auto_fec=false must disable")
	}
	tr := true
	if !autoFECEnabled(&tr) {
		t.Fatal("explicit auto_fec=true must enable")
	}
}
