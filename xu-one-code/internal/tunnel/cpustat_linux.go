//go:build linux

package tunnel

import (
	"os"
	"strconv"
	"strings"
)

type cpuCounter struct {
	Total uint64
	Idle  uint64
}

func readCPUCounterSlice() []cpuCounter {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return nil
	}
	var out []cpuCounter
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "cpu") || len(line) < 4 || line[3] < '0' || line[3] > '9' {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		var vals [8]uint64
		ok := true
		for i := 0; i < 8; i++ {
			v, err := strconv.ParseUint(f[i+1], 10, 64)
			if err != nil {
				ok = false
				break
			}
			vals[i] = v
		}
		if !ok {
			continue
		}
		var total uint64
		for _, v := range vals {
			total += v
		}
		out = append(out, cpuCounter{Total: total, Idle: vals[3] + vals[4]})
	}
	return out
}

// cpuSampler computes per-core busy percentages from /proc/stat deltas between
// consecutive samples. The first sample has no previous baseline and returns
// nil.
type cpuSampler struct {
	prev []cpuCounter
	have bool
}

func newCPUSampler() *cpuSampler { return &cpuSampler{} }

func (s *cpuSampler) sample() []float64 {
	cur := readCPUCounterSlice()
	if len(cur) == 0 {
		return nil
	}
	prev := s.prev
	s.prev = cur
	s.have = true
	if len(prev) != len(cur) {
		return nil
	}
	out := make([]float64, len(cur))
	for i := range cur {
		if cur[i].Total <= prev[i].Total {
			continue
		}
		dt := float64(cur[i].Total - prev[i].Total)
		di := float64(cur[i].Idle - prev[i].Idle)
		if di > dt {
			di = dt
		}
		pct := 100 * (1 - di/dt)
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		out[i] = pct
	}
	return out
}
