package tunnel

import "testing"

func TestAllocateWindowsSingleUsesAvailable(t *testing.T) {
	got := allocateWindows(1700, 128, []budgetDemand{{Need: 128}})
	if len(got) != 1 || got[0] != 1700 {
		t.Fatalf("single active alloc = %v, want [1700]", got)
	}
}

func TestAllocateWindowsDemandFirstBigNotSqueezed(t *testing.T) {
	// One big flow with sustained backlog plus three small active flows.
	active := []budgetDemand{
		{Need: 1600, Backlog: true, Weight: 20000},
		{Need: 128, Backlog: false, Weight: 50},
		{Need: 128, Backlog: false, Weight: 50},
		{Need: 128, Backlog: false, Weight: 50},
	}
	got := allocateWindows(2084, 128, active)
	if got[0] < 1600 {
		t.Fatalf("big flow got %d, want >=1600 (not B/4=521): %v", got[0], got)
	}
	for i := 1; i < 4; i++ {
		if got[i] != 128 {
			t.Fatalf("small flow %d got %d, want 128: %v", i, got[i], got)
		}
	}
	sum := 0
	for _, a := range got {
		sum += a
	}
	if sum > 2084 {
		t.Fatalf("sum alloc %d exceeds budget 2084: %v", sum, got)
	}
}

func TestAllocateWindowsScalesWhenOverBudget(t *testing.T) {
	active := []budgetDemand{
		{Need: 1600, Backlog: true, Weight: 1},
		{Need: 1600, Backlog: true, Weight: 1},
	}
	got := allocateWindows(2048, 128, active)
	if got[0]+got[1] != 2048 {
		t.Fatalf("sum = %d, want 2048: %v", got[0]+got[1], got)
	}
	if abs(got[0]-got[1]) > 1 {
		t.Fatalf("proportional split expected, got %v", got)
	}
}

func TestAllocateWindowsLeftoverOnlyToBacklog(t *testing.T) {
	active := []budgetDemand{{Need: 128}, {Need: 128}}
	got := allocateWindows(2084, 128, active)
	if got[0] != 128 || got[1] != 128 {
		t.Fatalf("non-backlogged flows should only get demand, got %v", got)
	}
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}