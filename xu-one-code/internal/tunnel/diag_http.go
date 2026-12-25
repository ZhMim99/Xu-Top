package tunnel

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"time"

	"github.com/xtaci/kcp-go/v5"
)

type diagSessionSnapshot struct {
	Remote   string `json:"remote"`
	WaitSnd  int    `json:"waitsnd"`
	Retrans  uint64 `json:"retrans"`
	Sent     uint64 `json:"sent"`
	Lost     uint64 `json:"lost"`
	SRTTms   int32  `json:"srtt_ms"`
	RTO      uint32 `json:"rto"`
	SndWnd   uint32 `json:"snd_wnd"`
	RmtWnd   uint32 `json:"rmt_wnd"`
	SndQueue int    `json:"snd_q"`
	SndBuf   int    `json:"snd_buf"`
}

type diagSnapshot struct {
	TimeUnix float64               `json:"time_unix"`
	TCP      interface{}           `json:"tcp"`
	KCP      kcpSnmp               `json:"kcp"`
	Limiters []limiterEntryStats   `json:"limiters"`
	Sessions []diagSessionSnapshot `json:"sessions"`
	Budget   *budgetSnapshot       `json:"budget,omitempty"`
	CPU      []cpuCounter          `json:"cpu"`
}

// startDiagHTTP starts a localhost-only diagnostic snapshot endpoint when
// XU_DIAG_HTTP is set (e.g. 127.0.0.1:19090). It is used only for diagnostics;
// normal deployments leave the env var unset.
func (s *Server) startDiagHTTP(ctx context.Context) {
	addr := os.Getenv("XU_DIAG_HTTP")
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/diag", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		snap := diagSnapshot{
			TimeUnix: float64(time.Now().UnixNano()) / 1e9,
			KCP:      readKCPSnmp(),
			Limiters: s.limiters.snapshot(),
			Budget:   s.budget.snapshot(),
			CPU:      readCPUCounterSlice(),
		}
		if s.pc != nil {
			snap.TCP = s.pc.Stats()
		}
		s.diagMu.Lock()
		type se struct {
			kc     *kcp.UDPSession
			remote string
		}
		seList := make([]se, 0, len(s.diagSessions))
		for kc, remote := range s.diagSessions {
			seList = append(seList, se{kc: kc, remote: remote})
		}
		s.diagMu.Unlock()
		snap.Sessions = make([]diagSessionSnapshot, 0, len(seList))
		for _, e := range seList {
			ws := kcpWindowStats(e.kc)
			sent, retrans, lost := e.kc.LossCounters()
			snap.Sessions = append(snap.Sessions, diagSessionSnapshot{
				Remote: e.remote, WaitSnd: kcpWaitSnd(e.kc), Retrans: retrans, Sent: sent, Lost: lost,
				SRTTms: e.kc.GetSRTT(), RTO: e.kc.GetRTO(),
				SndWnd: ws.SndWnd, RmtWnd: ws.RmtWnd, SndQueue: ws.SndQueue, SndBuf: ws.SndBuf,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	go func() {
		_ = srv.ListenAndServe()
	}()
}

type diagClientSessionSnapshot struct {
	ID         int    `json:"id"`
	Up         bool   `json:"up"`
	Healthy    bool   `json:"healthy"`
	Active     int    `json:"active"`
	WaitSnd    int    `json:"waitsnd"`
	SRTTms     int32  `json:"srtt_ms"`
	RTO        uint32 `json:"rto"`
	RxSegments uint64 `json:"rx_segments"`
	TxSegments uint64 `json:"tx_segments"`
	RxBytes    uint64 `json:"rx_bytes"`
	TxBytes    uint64 `json:"tx_bytes"`
	RxDropped  uint64 `json:"rx_dropped"`
	RxReplay   uint64 `json:"rx_replay"`
	RxBadAuth  uint64 `json:"rx_bad_auth"`
}

type diagClientTotals struct {
	RxSegments uint64 `json:"rx_segments"`
	TxSegments uint64 `json:"tx_segments"`
	RxBytes    uint64 `json:"rx_bytes"`
	TxBytes    uint64 `json:"tx_bytes"`
	RxDropped  uint64 `json:"rx_dropped"`
	RxReplay   uint64 `json:"rx_replay"`
	RxBadAuth  uint64 `json:"rx_bad_auth"`
}

type diagClientSnapshot struct {
	TimeUnix float64                     `json:"time_unix"`
	KCP      kcpSnmp                     `json:"kcp"`
	Pool     []diagClientSessionSnapshot `json:"pool"`
	Totals   diagClientTotals            `json:"totals"`
}

// startClientDiagHTTP exposes a localhost-only diagnostic JSON endpoint on the
// client when XU_DIAG_HTTP is set. It reports process-wide KCP SNMP counters
// (including retransmission classification and received duplicate segments)
// plus per-session FakeTCP receive counts. Normal deployments do not set it.
func startClientDiagHTTP(ctx context.Context, c *Client) {
	addr := os.Getenv("XU_DIAG_HTTP")
	if addr == "" {
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/diag", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		snap := diagClientSnapshot{
			TimeUnix: float64(time.Now().UnixNano()) / 1e9,
			KCP:      readKCPSnmp(),
		}
		for _, s := range c.poolSnapshots() {
			row := diagClientSessionSnapshot{
				ID: s.ID, Up: s.Up, Healthy: s.Healthy, Active: s.Active,
				WaitSnd: s.WaitSnd, SRTTms: s.SRTT, RTO: s.RTO,
				RxSegments: s.RxSegments, TxSegments: s.TxSegments,
				RxBytes: s.RxBytes, TxBytes: s.TxBytes,
				RxDropped: s.RxDropped, RxReplay: s.RxReplay, RxBadAuth: s.RxBadAuth,
			}
			snap.Pool = append(snap.Pool, row)
			snap.Totals.RxSegments += s.RxSegments
			snap.Totals.TxSegments += s.TxSegments
			snap.Totals.RxBytes += s.RxBytes
			snap.Totals.TxBytes += s.TxBytes
			snap.Totals.RxDropped += s.RxDropped
			snap.Totals.RxReplay += s.RxReplay
			snap.Totals.RxBadAuth += s.RxBadAuth
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 2 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	go func() {
		_ = srv.ListenAndServe()
	}()
}
