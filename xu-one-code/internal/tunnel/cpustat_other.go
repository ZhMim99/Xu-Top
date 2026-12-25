//go:build !linux

package tunnel

type cpuCounter struct {
	Total uint64
	Idle  uint64
}

func readCPUCounterSlice() []cpuCounter { return nil }

// cpuSampler is a no-op on non-Linux builds; per-core /proc/stat accounting is
// only used by the Linux server diagnostics.
type cpuSampler struct{}

func newCPUSampler() *cpuSampler { return &cpuSampler{} }

func (s *cpuSampler) sample() []float64 { return nil }
