package tunnel

import (
	"log"
	"time"

	kcp "github.com/xtaci/kcp-go/v5"
)

// Adaptive FEC parity pruning.
//
// kcp-go is configured with Reed-Solomon FEC (default 10/3). Sending all
// three parity shards on a clean path wastes ~30% of wire bandwidth, which is
// exactly the wrong trade-off on a low-loss, high-bandwidth path such as AWS;
// on a lossy path the full 10/3 protection is essential. Instead of
// re-creating KCP sessions, the local kcp-go copy exposes SetFECParityLimit:
// it keeps the FEC sequence space intact but only transmits the first N
// parity shards of each block. The receiver sees skipped shards as ordinary
// erasures, so the encoder/decoder stay in sync.
//
// The controller polls two cheap per-interval signals every 3 seconds:
//   - FakeTCP per-peer missing-bytes ratio (raw path loss estimate from the
//     local inbound direction, reorder-tolerant: a late out-of-order segment
//     fills its hole instead of being counted as permanent loss),
//   - KCP retransmission ratio for this session (loss that FEC did not hide).
//
// It takes the larger estimate, smooths with an EWMA, increases parity
// immediately when loss rises, and decreases one shard at a time only after
// three consecutive clean samples. That hysteresis prevents flapping when
// full FEC is hiding a lossy path.
//
// Limitation: each side controls its own outgoing parity and estimates path
// loss from its inbound direction, so the scheme assumes roughly symmetric
// loss. If the two directions differ drastically, set auto_fec=false and
// configure fec_parity explicitly on both ends.

const (
	fecSampleInterval = 3 * time.Second
	fecEWMAAlpha      = 0.35
)

// autoFECEnabled treats an omitted auto_fec field as enabled.
func autoFECEnabled(v *bool) bool { return v == nil || *v }

type fecSampleFunc func() (gapBytes, dataBytes uint64)

// startFECController starts the adaptive parity controller for one KCP
// session. sample reports cumulative FakeTCP wire gap/data counters for the
// session's peer. It returns a stop function that waits for the goroutine.
func startFECController(sess *kcp.UDPSession, maxParity int, enabled bool, logger *log.Logger, sample fecSampleFunc) func() {
	if !enabled || maxParity <= 0 || sess == nil {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(fecSampleInterval)
		defer ticker.Stop()
		limit := maxParity
		ewma := 0.0
		haveEWMA := false
		cleanStreak := 0
		var holdUntil time.Time
		prevSent, prevRetrans, _ := sess.LossCounters()
		var prevGap, prevData uint64
		if sample != nil {
			prevGap, prevData = sample()
		}
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				sent, retrans, _ := sess.LossCounters()
				ds, dr := sent-prevSent, retrans-prevRetrans
				prevSent, prevRetrans = sent, retrans
				var gapRatio, retransRatio float64
				var dgap, ddata, activityBytes uint64
				if sample != nil {
					g, d := sample()
					var reset bool
					gapRatio, activityBytes, reset = fecIntervalLoss(prevGap, prevData, g, d)
					if !reset {
						dgap = 0
						if g > prevGap {
							dgap = g - prevGap
						}
						ddata = d - prevData
					}
					prevGap, prevData = g, d
				}
				if ds > 0 {
					retransRatio = float64(dr) / float64(ds)
					if retransRatio > 1 {
						retransRatio = 1
					}
				}
				active := ds >= 50 || activityBytes >= 4096 || dgap+ddata >= 4096
				if !active {
					continue
				}
				loss := gapRatio
				if retransRatio > loss {
					loss = retransRatio
				}
				if !haveEWMA {
					ewma = loss
					haveEWMA = true
				} else {
					ewma = (1-fecEWMAAlpha)*ewma + fecEWMAAlpha*loss
				}
				desired := fecDesiredLimit(ewma, maxParity)
				if desired > limit {
					cleanStreak = 0
					limit = desired
					holdUntil = time.Now().Add(15 * time.Second)
					sess.SetFECParityLimit(limit)
					if logger != nil {
						logger.Printf("fec: increasing parity to %d/%d (ewma_loss=%.3f%%, retrans=%.3f%%, gap=%.3f%%)",
							limit, maxParity, ewma*100, retransRatio*100, gapRatio*100)
					}
					continue
				}
				if desired == limit || desired > limit-1 {
					cleanStreak = 0
					continue
				}
				// Loss is low: wait for a sustained clean streak and a
				// post-increase hold-off, then prune one parity shard per
				// sample; keep the streak so a clean path walks 3 -> 2 -> 1 -> 0.
				// A very clean path (desired == 0, i.e. EWMA < 0.8%) only needs
				// one clean sample per shard so full FEC overhead is removed in
				// roughly 9 s instead of 18 s; intermediate losses stay more
				// conservative (two samples per shard).
				if time.Now().Before(holdUntil) {
					cleanStreak = 0
					continue
				}
				cleanStreak++
				need := 2
				if desired == 0 {
					need = 1
				}
				if cleanStreak >= need {
					cleanStreak = 0
					limit--
					if limit < desired {
						limit = desired
					}
					sess.SetFECParityLimit(limit)
					if logger != nil {
						logger.Printf("fec: pruning parity to %d/%d (ewma_loss=%.3f%%, retrans=%.3f%%, gap=%.3f%%)",
							limit, maxParity, ewma*100, retransRatio*100, gapRatio*100)
					}
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// fecIntervalLoss turns two samples of (currently missing bytes, received
// bytes) into a loss ratio for the interval. A late out-of-order segment fills
// its previously missing hole, so only growth of the still-missing count over
// the newly covered sequence space counts as loss. reset is true when the
// peer's counters went backwards (new handshake on the same 4-tuple).
func fecIntervalLoss(prevMissing, prevData, missing, data uint64) (ratio float64, activity uint64, reset bool) {
	if data < prevData {
		return 0, 0, true
	}
	prevTotal := prevMissing + prevData
	total := missing + data
	if total <= prevTotal {
		return 0, 0, false
	}
	activity = total - prevTotal
	var addedMissing uint64
	if missing > prevMissing {
		addedMissing = missing - prevMissing
	}
	ratio = float64(addedMissing) / float64(activity)
	if ratio > 1 {
		ratio = 1
	}
	return ratio, activity, false
}

// fecDesiredLimit maps an EWMA loss estimate to the number of parity shards
// to keep transmitting. Thresholds are deliberately conservative: only a
// clean path (<0.8% observed loss, matching kcp-over-tcp's documented 1.0x
// FEC factor below ~1% loss) loses all parity, and loss above 3.5% keeps the
// full configured protection.
func fecDesiredLimit(ewma float64, maxParity int) int {
	if maxParity <= 0 {
		return 0
	}
	desired := maxParity
	switch {
	case ewma < 0.008:
		desired = 0
	case ewma < 0.015:
		desired = 1
	case ewma < 0.035:
		desired = 2
	}
	if desired > maxParity {
		desired = maxParity
	}
	return desired
}
