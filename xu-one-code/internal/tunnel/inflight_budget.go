package tunnel

import (
	"context"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/xtaci/kcp-go/v5"
)

const (
	budgetTickInterval   = 100 * time.Millisecond
	budgetMinWindow      = 16
	budgetActiveHoldMin  = 250 * time.Millisecond
	budgetIdleHold       = 5 * time.Second
	budgetRTTUpHold      = 60 * time.Second
	budgetDemandHeadroom = 1.15
	budgetHistoryMax     = 900 // ~15 minutes at one sample per second
)

// budgetSession is one authenticated server-side KCP session tracked by the
// inflight budget manager.
type budgetSession struct {
	kc         *kcp.UDPSession
	remote     string
	recvWindow int
	lastSent   uint64
	lastTick   time.Time
	rateSegSec float64
	waitSnd    int
	alloc      int
	backlogCnt int
	lastActive time.Time
	active     bool
}

type budgetClient struct {
	key         string
	sessions    map[*budgetSession]struct{}
	rtt0        time.Duration
	hasRTT      bool
	rttLastChg  time.Time
	rttUpSince  time.Time
	lastTick    time.Time
	lastBudget  int
	lastDesired int
}

type budgetHistoryPoint struct {
	Time        float64 `json:"t"`
	Key         string  `json:"key"`
	RTT0ms      float64 `json:"rtt0_ms"`
	Desired     int     `json:"desired"`
	Budget      int     `json:"budget"`
	Active      int     `json:"active"`
	Idle        int     `json:"idle"`
	WaitSnd     int     `json:"waitsnd"`
	Backlogged  int     `json:"backlogged"`
	AllocSorted []int   `json:"allocs,omitempty"`
}

type budgetSessionSnapshot struct {
	Remote     string  `json:"remote"`
	Active     bool    `json:"active"`
	WaitSnd    int     `json:"waitsnd"`
	Alloc      int     `json:"alloc"`
	Demand     int     `json:"demand"`
	RateSegSec float64 `json:"rate_seg_s"`
	Backlog    bool    `json:"sustained_backlog"`
}

type budgetClientSnapshot struct {
	Key        string                  `json:"key"`
	RTT0ms     float64                 `json:"rtt0_ms"`
	Desired    int                     `json:"desired"`
	Budget     int                     `json:"budget"`
	IdleDeduct int                     `json:"idle_deduct"`
	Active     int                     `json:"active"`
	Idle       int                     `json:"idle"`
	WaitSnd    int                     `json:"waitsnd"`
	Sessions   []budgetSessionSnapshot `json:"sessions"`
}

type budgetSnapshot struct {
	Enabled       bool                   `json:"enabled"`
	Alpha         float64                `json:"alpha"`
	GlobalBudget  int                    `json:"global_budget"`
	IdleWindow    int                    `json:"idle_window"`
	MSS           int                    `json:"mss"`
	RateBps       int64                  `json:"rate_bps"`
	GlobalUsed    int                    `json:"global_used"`
	ActiveClients int                    `json:"active_clients"`
	Clients       []budgetClientSnapshot `json:"clients"`
	History       []budgetHistoryPoint   `json:"history"`
}

// InflightBudgetManager shares a demand-aware send-window budget among all
// sessions belonging to the same client and enforces a server-wide total.
type InflightBudgetManager struct {
	mu                 sync.Mutex
	alpha              float64
	globalBudget       int
	idleWindow         int
	rateBps            int64
	mss                int
	clients            map[string]*budgetClient
	history            []budgetHistoryPoint
	lastHistory        time.Time
	lastSnapshotGlobal int
}

func newInflightBudgetManager(cfg ServerConfig) *InflightBudgetManager {
	if !cfg.InflightBudget || cfg.TxRateKBps <= 0 {
		return nil
	}
	mss := cfg.MTU - 72
	if mss < 256 {
		mss = 256
	}
	return &InflightBudgetManager{
		alpha:        cfg.InflightBudgetAlpha,
		globalBudget: cfg.InflightBudgetGlobal,
		idleWindow:   cfg.InflightIdleWindow,
		rateBps:      txBytesPerSec(cfg.TxRateKBps),
		mss:          mss,
		clients:      make(map[string]*budgetClient),
	}
}

func (m *InflightBudgetManager) register(key string, kc *kcp.UDPSession, remote string, recvWindow int) {
	if m == nil {
		return
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.clients[key]
	if c == nil {
		c = &budgetClient{key: key, sessions: make(map[*budgetSession]struct{}), lastTick: now}
		m.clients[key] = c
	}
	s := &budgetSession{
		kc: kc, remote: remote, recvWindow: recvWindow,
		alloc: m.idleWindow, lastTick: now,
	}
	c.sessions[s] = struct{}{}
	// Start bounded; the ticker promotes active sessions.
	kc.SetWindowSize(m.idleWindow, recvWindow)
}

func (m *InflightBudgetManager) unregister(kc *kcp.UDPSession) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, c := range m.clients {
		for s := range c.sessions {
			if s.kc == kc {
				delete(c.sessions, s)
				if len(c.sessions) == 0 {
					delete(m.clients, key)
				}
				return
			}
		}
	}
}

func (m *InflightBudgetManager) run(ctx context.Context) {
	if m == nil {
		return
	}
	t := time.NewTicker(budgetTickInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			m.tick(now)
		}
	}
}

type budgetDemand struct {
	Need    int
	Backlog bool
	Weight  float64
}

// allocateWindows applies demand-first allocation and gives any remaining
// budget to sessions that have shown sustained backlog. With one active
// session it receives the whole available budget so single-stream throughput
// never regresses. active is modified/allocation returned in the same order.
func allocateWindows(avail, idleWindow int, active []budgetDemand) []int {
	n := len(active)
	if n == 0 {
		return nil
	}
	if avail < budgetMinWindow {
		avail = budgetMinWindow
	}
	if n == 1 {
		return []int{avail}
	}
	minAlloc := idleWindow
	if minAlloc*n > avail {
		minAlloc = avail / n
	}
	if minAlloc < budgetMinWindow {
		minAlloc = budgetMinWindow
	}
	alloc := make([]int, n)
	sumNeed := 0
	for i, d := range active {
		need := d.Need
		if need < minAlloc {
			need = minAlloc
		}
		if need > avail {
			need = avail
		}
		alloc[i] = need
		sumNeed += need
	}
	if sumNeed <= avail {
		leftover := avail - sumNeed
		weightSum := 0.0
		for i, d := range active {
			if d.Backlog {
				w := d.Weight
				if w <= 0 {
					w = float64(alloc[i])
				}
				weightSum += w
			}
		}
		if weightSum > 0 && leftover > 0 {
			// Give the leftover to sessions with sustained backlog, in
			// proportion to their demand/rate weight.
			given := 0
			for i, d := range active {
				if !d.Backlog {
					continue
				}
				w := d.Weight
				if w <= 0 {
					w = float64(alloc[i])
				}
				add := int(math.Floor(float64(leftover) * w / weightSum))
				alloc[i] += add
				given += add
			}
			// Hand out rounding remainder to the largest backlogged session.
			rem := leftover - given
			if rem > 0 {
				best := -1
				for i, d := range active {
					if d.Backlog && (best < 0 || alloc[i] > alloc[best]) {
						best = i
					}
				}
				if best >= 0 {
					alloc[best] += rem
				}
			}
		}
		return alloc
	}
	// Demand exceeds available budget: scale down proportionally with a floor.
	total := 0
	for i, d := range active {
		need := d.Need
		if need < minAlloc {
			need = minAlloc
		}
		a := int(math.Floor(float64(need) * float64(avail) / float64(sumNeed)))
		if a < minAlloc {
			a = minAlloc
		}
		alloc[i] = a
		total += a
	}
	// Reconcile rounding so sum(alloc) == avail.
	for total > avail {
		best := -1
		for i := range alloc {
			if alloc[i] > minAlloc && (best < 0 || alloc[i] > alloc[best]) {
				best = i
			}
		}
		if best < 0 {
			break
		}
		alloc[best]--
		total--
	}
	for total < avail {
		best := 0
		for i := range active {
			if active[i].Need > active[best].Need {
				best = i
			}
		}
		alloc[best]++
		total++
	}
	return alloc
}

func (m *InflightBudgetManager) tick(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	type clientWork struct {
		c            *budgetClient
		active       []*budgetSession
		idle         []*budgetSession
		activeCount  int
		idleCount    int
		totalWait    int
		totalDelta   uint64
		drained      bool
		desired      int
		globalDemand int
		effBudget    int
	}
	works := make([]*clientWork, 0, len(m.clients))
	sumGlobalDemand := 0

	for _, c := range m.clients {
		dt := now.Sub(c.lastTick)
		if dt <= 0 {
			dt = budgetTickInterval
		}
		c.lastTick = now
		w := &clientWork{c: c}
		var minSRTT int32
		var totalWait int
		var totalDelta uint64
		for s := range c.sessions {
			ws := kcpWaitSnd(s.kc)
			if ws < 0 {
				ws = 0
			}
			sent, _, _ := s.kc.LossCounters()
			var delta uint64
			if sent >= s.lastSent {
				delta = sent - s.lastSent
			}
			s.lastSent = sent
			rate := float64(delta) / dt.Seconds()
			if s.lastTick.IsZero() {
				s.rateSegSec = rate
			} else {
				s.rateSegSec = 0.6*s.rateSegSec + 0.4*rate
			}
			s.lastTick = now
			s.waitSnd = ws
			if ws > 0 || delta > 0 {
				s.lastActive = now
			}
			hold := budgetActiveHoldMin
			if 2*c.rtt0 > hold && c.hasRTT {
				hold = 2 * c.rtt0
			}
			s.active = ws > 0 || (!s.lastActive.IsZero() && now.Sub(s.lastActive) <= hold)
			if s.active && s.alloc > 0 && ws >= int(0.8*float64(s.alloc)) {
				if s.backlogCnt < 1000 {
					s.backlogCnt++
				}
			} else if !s.active || ws == 0 {
				s.backlogCnt = 0
			}
			if s.active {
				w.active = append(w.active, s)
			} else {
				w.idle = append(w.idle, s)
			}
			totalWait += ws
			totalDelta += delta
			if srtt := s.kc.GetSRTT(); srtt > 0 && (minSRTT == 0 || srtt < minSRTT) {
				minSRTT = srtt
			}
		}
		w.totalWait = totalWait
		w.totalDelta = totalDelta
		w.drained = totalWait == 0 && totalDelta == 0
		w.activeCount = len(w.active)
		w.idleCount = len(w.idle)

		// Update rtt0: lower samples are accepted immediately; upward moves
		// are only accepted from drained/idle periods, must persist for 5s,
		// and are rate-limited to once per 60s. Under sustained load rtt0 can
		// therefore never rise.
		if minSRTT > 0 {
			sample := time.Duration(minSRTT) * time.Millisecond
			switch {
			case !c.hasRTT:
				c.rtt0 = sample
				c.hasRTT = true
				c.rttLastChg = now
			case sample < c.rtt0:
				c.rtt0 = sample
				c.rttLastChg = now
				c.rttUpSince = time.Time{}
			case sample > c.rtt0 && w.drained:
				if c.rttUpSince.IsZero() {
					c.rttUpSince = now
				}
				if now.Sub(c.rttUpSince) >= budgetIdleHold && now.Sub(c.rttLastChg) >= budgetRTTUpHold {
					c.rtt0 = sample
					c.rttLastChg = now
					c.rttUpSince = time.Time{}
				}
			default:
				c.rttUpSince = time.Time{}
			}
		}
		rtt := c.rtt0
		if !c.hasRTT || rtt <= 0 {
			rtt = 50 * time.Millisecond
		}
		desired := int(math.Ceil(float64(m.rateBps) * rtt.Seconds() / float64(m.mss) * m.alpha))
		if desired < 256 {
			desired = 256
		}
		if desired > m.globalBudget {
			desired = m.globalBudget
		}
		w.desired = desired
		if w.activeCount > 0 {
			w.globalDemand = desired
		} else {
			w.globalDemand = len(c.sessions) * m.idleWindow
		}
		sumGlobalDemand += w.globalDemand
		works = append(works, w)
	}

	// Global budget: scale active clients' budgets if their combined desired
	// budget would exceed the server-wide total. Idle sessions still consume
	// their idle window from the client's budget. Inactive clients only claim
	// idle windows.
	globalUsed := 0
	for _, w := range works {
		w.effBudget = w.desired
		if w.activeCount == 0 {
			w.effBudget = len(w.c.sessions) * m.idleWindow
		}
	}
	if sumGlobalDemand > m.globalBudget && sumGlobalDemand > 0 {
		for _, w := range works {
			if w.activeCount == 0 {
				continue
			}
			scaled := int(math.Floor(float64(w.desired) * float64(m.globalBudget) / float64(sumGlobalDemand)))
			minKeep := len(w.c.sessions) * m.idleWindow
			if scaled < minKeep {
				scaled = minKeep
			}
			if scaled < budgetMinWindow {
				scaled = budgetMinWindow
			}
			w.effBudget = scaled
		}
		// If minimum floors made the sum exceed global, trim the largest.
		sumEff := 0
		for _, w := range works {
			sumEff += w.effBudget
		}
		for sumEff > m.globalBudget {
			best := -1
			for i, w := range works {
				if w.effBudget > len(w.c.sessions)*m.idleWindow && (best < 0 || w.effBudget > works[best].effBudget) {
					best = i
				}
			}
			if best < 0 {
				break
			}
			works[best].effBudget--
			sumEff--
		}
	}
	for _, w := range works {
		globalUsed += w.effBudget
	}

	for _, w := range works {
		c := w.c
		c.lastBudget = w.effBudget
		c.lastDesired = w.desired
		idleDeduct := w.idleCount * m.idleWindow
		avail := w.effBudget - idleDeduct
		if avail < 0 {
			avail = 0
		}
		demands := make([]budgetDemand, len(w.active))
		weights := make([]float64, len(w.active))
		for i, s := range w.active {
			rtt := c.rtt0
			if !c.hasRTT || rtt <= 0 {
				rtt = 50 * time.Millisecond
			}
			need := int(math.Ceil(s.rateSegSec * rtt.Seconds() * budgetDemandHeadroom))
			if need < m.idleWindow {
				need = m.idleWindow
			}
			backlog := s.backlogCnt >= 2
			weights[i] = math.Max(1, s.rateSegSec)
			demands[i] = budgetDemand{
				Need: need, Backlog: backlog,
				Weight: weights[i],
			}
		}
		allocs := allocateWindows(avail, m.idleWindow, demands)
		for _, s := range w.idle {
			if s.alloc != m.idleWindow {
				s.kc.SetWindowSize(m.idleWindow, s.recvWindow)
				s.alloc = m.idleWindow
			}
			s.backlogCnt = 0
		}
		for i, s := range w.active {
			a := allocs[i]
			if a != s.alloc {
				s.kc.SetWindowSize(a, s.recvWindow)
				s.alloc = a
			}
		}
		w.c.lastBudget = w.effBudget
	}

	// Record at most one history point per second.
	if now.Sub(m.lastHistory) >= time.Second {
		m.lastHistory = now
		for _, w := range works {
			pt := budgetHistoryPoint{
				Time:    float64(now.UnixNano()) / 1e9,
				Key:     w.c.key,
				Budget:  w.effBudget,
				Desired: w.desired,
				Active:  w.activeCount,
				Idle:    w.idleCount,
				WaitSnd: w.totalWait,
			}
			if w.c.hasRTT {
				pt.RTT0ms = float64(w.c.rtt0) / float64(time.Millisecond)
			}
			for _, s := range w.active {
				if s.backlogCnt >= 2 {
					pt.Backlogged++
				}
			}
			for _, s := range w.active {
				pt.AllocSorted = append(pt.AllocSorted, s.alloc)
			}
			sort.Slice(pt.AllocSorted, func(i, j int) bool { return pt.AllocSorted[i] > pt.AllocSorted[j] })
			m.history = append(m.history, pt)
		}
		if len(m.history) > budgetHistoryMax {
			m.history = m.history[len(m.history)-budgetHistoryMax:]
		}
	}
	m.lastSnapshotGlobal = globalUsed
}

func (m *InflightBudgetManager) snapshot() *budgetSnapshot {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := &budgetSnapshot{
		Enabled: true, Alpha: m.alpha, GlobalBudget: m.globalBudget,
		IdleWindow: m.idleWindow, MSS: m.mss, RateBps: m.rateBps,
		GlobalUsed: m.lastSnapshotGlobal,
		History:    append([]budgetHistoryPoint(nil), m.history...),
	}
	for _, c := range m.clients {
		row := budgetClientSnapshot{Key: c.key, Desired: c.lastDesired, Budget: c.lastBudget}
		if c.hasRTT {
			row.RTT0ms = float64(c.rtt0) / float64(time.Millisecond)
		}
		for s := range c.sessions {
			ss := budgetSessionSnapshot{
				Remote: s.remote, Active: s.active, WaitSnd: s.waitSnd,
				Alloc: s.alloc, RateSegSec: s.rateSegSec,
				Backlog: s.backlogCnt >= 2,
			}
			// Best-effort demand at snapshot time.
			rtt := c.rtt0
			if !c.hasRTT || rtt <= 0 {
				rtt = 50 * time.Millisecond
			}
			ss.Demand = int(math.Ceil(s.rateSegSec * rtt.Seconds() * budgetDemandHeadroom))
			if ss.Demand < m.idleWindow {
				ss.Demand = m.idleWindow
			}
			if s.active {
				row.Active++
			} else {
				row.Idle++
			}
			row.WaitSnd += s.waitSnd
			row.Sessions = append(row.Sessions, ss)
		}
		row.IdleDeduct = row.Idle * m.idleWindow
		if row.Active > 0 {
			snap.ActiveClients++
		}
		snap.Clients = append(snap.Clients, row)
	}
	sort.Slice(snap.Clients, func(i, j int) bool { return snap.Clients[i].Key < snap.Clients[j].Key })
	return snap
}
