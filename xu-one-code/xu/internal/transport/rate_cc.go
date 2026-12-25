package transport

import (
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/quic-go/congestion"
	"github.com/sagernet/quic-go/monotime"
	singlogger "github.com/sagernet/sing/common/logger"
	hyCC "github.com/sagernet/sing-quic/hysteria/congestion"
)

// rateCC 是 Xu-One 的自研"定速"拥塞控制（cc: rate）。
//
// 固定档（down_mbps/up_mbps > 0）：沿用 hysteria brutal 的定速 pacing
// （bps/ackRate，ackRate 下限 0.8），并加 cwnd 硬上限 rateCwndCap。
//
// 自适应档（mbps <= 0）：bps 从 rateAdaptInitBps 起步，每 rateAdaptInterval
// 按"投递率 vs pacing 目标 + RTT 排队信号"做 AIMD（不使用 loss 作为主信号：
// udpfec 下 FEC 会把丢包修好，QUIC 看到的 loss 常为 0）。
type rateCC struct {
	inner   *hyCC.BrutalSender
	maxCwnd congestion.ByteCount
}

// rateCwndCap 是定速模式下 cwnd 的硬上限。
const rateCwndCap = 4 << 20

// NewRateCC 创建定速拥塞控制。mbps > 0 为固定档，mbps <= 0 为自适应档。
func NewRateCC(initialPacketSize congestion.ByteCount, mbps int) congestion.CongestionControlEx {
	if mbps <= 0 {
		return newAdaptiveRateCC(initialPacketSize)
	}
	bs := hyCC.NewBrutalSender(uint64(mbps)*125000, initialPacketSize, false, singlogger.NOP())
	return &rateCC{inner: bs, maxCwnd: rateCwndCap}
}

func (c *rateCC) window() congestion.ByteCount {
	w := c.inner.GetCongestionWindow()
	if w > c.maxCwnd {
		w = c.maxCwnd
	}
	return w
}

func (c *rateCC) SetRTTStatsProvider(p congestion.RTTStatsProvider) { c.inner.SetRTTStatsProvider(p) }
func (c *rateCC) TimeUntilSend(inFlight congestion.ByteCount) monotime.Time {
	return c.inner.TimeUntilSend(inFlight)
}
func (c *rateCC) HasPacingBudget(now monotime.Time) bool { return c.inner.HasPacingBudget(now) }
func (c *rateCC) OnPacketSent(sentTime monotime.Time, bytesInFlight congestion.ByteCount, pn congestion.PacketNumber, bytes congestion.ByteCount, isRetransmittable bool) {
	c.inner.OnPacketSent(sentTime, bytesInFlight, pn, bytes, isRetransmittable)
}
func (c *rateCC) CanSend(bytesInFlight congestion.ByteCount) bool { return bytesInFlight < c.window() }
func (c *rateCC) MaybeExitSlowStart()                              {}
func (c *rateCC) OnPacketAcked(n congestion.PacketNumber, acked, prior congestion.ByteCount, t monotime.Time) {
	c.inner.OnPacketAcked(n, acked, prior, t)
}
func (c *rateCC) OnCongestionEvent(n congestion.PacketNumber, lost, prior congestion.ByteCount) {
	c.inner.OnCongestionEvent(n, lost, prior)
}
func (c *rateCC) OnRetransmissionTimeout(r bool)            { c.inner.OnRetransmissionTimeout(r) }
func (c *rateCC) SetMaxDatagramSize(s congestion.ByteCount) { c.inner.SetMaxDatagramSize(s) }
func (c *rateCC) InSlowStart() bool                         { return c.inner.InSlowStart() }
func (c *rateCC) InRecovery() bool                          { return c.inner.InRecovery() }
func (c *rateCC) GetCongestionWindow() congestion.ByteCount { return c.window() }
func (c *rateCC) OnCongestionEventEx(priorInFlight congestion.ByteCount, eventTime monotime.Time, acked []congestion.AckedPacketInfo, lost []congestion.LostPacketInfo) {
	c.inner.OnCongestionEventEx(priorInFlight, eventTime, acked, lost)
}
func (c *rateCC) OnPacketNeutered(pn congestion.PacketNumber)        { c.inner.OnPacketNeutered(pn) }
func (c *rateCC) OnPacketsLost(leastUnacked congestion.PacketNumber) { c.inner.OnPacketsLost(leastUnacked) }
func (c *rateCC) OnAppLimited(bytesInFlight congestion.ByteCount)    { c.inner.OnAppLimited(bytesInFlight) }

// ---------------------------------------------------------------------------
// 自适应定速档（cc: rate + down_mbps: 0）
// ---------------------------------------------------------------------------

const (
	rateAdaptInitBps    = 8 << 20  // 起步 8MB/s = 64Mbps
	rateAdaptMinBps     = 1 << 20  // 下限 1MB/s
	rateAdaptMaxBps     = 30 << 20 // 探测上限 30MB/s（实测：pps 26800 左右起会触发线路 UDP 限速；MTU 1400 后同吞吐 pps 降到 ~22000）
	rateAdaptInterval   = 250 * time.Millisecond
	rateAdaptMinSample  = 40   // 每窗口至少这么多 ack+lost 包才判定
	rateAdaptHiLoss     = 0.06 // 丢包超过 6% 判拥塞
	rateAdaptLoLoss     = 0.015
	rateAdaptUp         = 1.15 // 无拥塞时 ×1.15/250ms（约 1.5s 从 12 爬到 26）
	rateAdaptDown       = 0.85
	rateAdaptMaxCuts    = 4    // 连续降速最多这么多次：超过说明是线路中断而非拥塞，不再往地板砍
	rateAdaptBusyFrac   = 0.80 // 窗口内实际发送 >= bps×该比例才算"饱和窗口"
	rateAdaptPacerDelay = 4 * time.Millisecond

	// 解卡：持续发送、inflight 顶满且超过该时长没有新 ACK 时，判为链路冻结
	// （如 AWS ENA 突发额度耗尽/线路侧对持续高码率 UDP 限速：网卡停发、ACK
	// 不回、cwnd 顶死、srtt 越拉越大、PTO 越退越长，实测 ~8-10s 才自然恢复）。
	// 触发即硬重置：清 pacing 桶 + 放行少量 cwnd 外探测包，每 ackTimeout 再探
	// 一次，让冻结提前唤醒，而不是干等 PTO。
	rateStuckAckTimeout   = 500 * time.Millisecond
	rateStuckProbePackets = 8 // 每次解卡重置放行的 cwnd 外探测包数
)

type adaptiveRateCC struct {
	mu sync.Mutex

	bps float64 // 当前 pacing 目标, bytes/s

	maxDatagramSize  congestion.ByteCount
	budgetAtLastSent congestion.ByteCount
	lastSentTime     monotime.Time

	rtt congestion.RTTStatsProvider

	winStart    time.Time
	winAck      uint64
	winLost     uint64
	winAckByte  uint64
	winSentByte uint64 // 窗口内实际发出的字节（OnPacketSent 累计）
	winSentPkts uint64
	downStreak  int // 连续被判 down 的窗口数

	lastAckTime    monotime.Time // 最近一次收到 ACK 的 monotime（OnPacketAcked）
	stuckProbeLeft int           // 当前解卡窗口内还允许发出的 cwnd 外探测包数
	stuckResetAt   monotime.Time // 上次解卡重置时刻，节流为每 ackTimeout 最多重置一次

	lastInFlight atomic.Int64
}

func newAdaptiveRateCC(initialPacketSize congestion.ByteCount) congestion.CongestionControlEx {
	return &adaptiveRateCC{
		bps:              rateAdaptInitBps,
		maxDatagramSize:  initialPacketSize,
		budgetAtLastSent: 10 * initialPacketSize,
	}
}

func (c *adaptiveRateCC) maxBurstLocked() congestion.ByteCount {
	b := congestion.ByteCount(rateAdaptPacerDelay.Nanoseconds() * int64(c.bps) / 1e9)
	if m := 10 * c.maxDatagramSize; b < m {
		b = m
	}
	return b
}

func (c *adaptiveRateCC) budgetLocked(now monotime.Time) congestion.ByteCount {
	if c.lastSentTime.IsZero() {
		return c.maxBurstLocked()
	}
	budget := c.budgetAtLastSent + congestion.ByteCount(c.bps*float64(now.Sub(c.lastSentTime).Nanoseconds())/1e9)
	if budget < 0 {
		budget = 1<<62 - 1
	}
	if mb := c.maxBurstLocked(); budget > mb {
		budget = mb
	}
	return budget
}

func (c *adaptiveRateCC) windowLocked() congestion.ByteCount {
	rtt := 100 * time.Millisecond
	if c.rtt != nil {
		if s := c.rtt.SmoothedRTT(); s > 0 {
			rtt = s
		}
	}
	w := congestion.ByteCount(c.bps * rtt.Seconds() * 2)
	if minW := 4 * c.maxDatagramSize; w < minW {
		w = minW
	}
	if w > rateCwndCap {
		w = rateCwndCap
	}
	return w
}

func (c *adaptiveRateCC) SetRTTStatsProvider(p congestion.RTTStatsProvider) {
	c.mu.Lock()
	c.rtt = p
	c.mu.Unlock()
}

func (c *adaptiveRateCC) TimeUntilSend(inFlight congestion.ByteCount) monotime.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.budgetAtLastSent >= c.maxDatagramSize {
		return monotime.Time(0)
	}
	diff := float64(c.maxDatagramSize - c.budgetAtLastSent)
	if c.bps <= 0 {
		return monotime.Time(0)
	}
	d := time.Duration(diff * 1e9 / c.bps)
	if d < congestion.MinPacingDelay {
		d = congestion.MinPacingDelay
	}
	return c.lastSentTime.Add(d)
}

func (c *adaptiveRateCC) HasPacingBudget(now monotime.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.budgetLocked(now) >= c.maxDatagramSize
}

func (c *adaptiveRateCC) OnPacketSent(sentTime monotime.Time, bytesInFlight congestion.ByteCount, pn congestion.PacketNumber, bytes congestion.ByteCount, isRetransmittable bool) {
	c.mu.Lock()
	c.checkStuckLocked(sentTime)
	if c.stuckProbeLeft > 0 {
		c.stuckProbeLeft--
	}
	c.winSentByte += uint64(bytes)
	c.winSentPkts++
	budget := c.budgetLocked(sentTime)
	if bytes > budget {
		c.budgetAtLastSent = 0
	} else {
		c.budgetAtLastSent = budget - bytes
	}
	c.lastSentTime = sentTime
	c.mu.Unlock()
}

func (c *adaptiveRateCC) CanSend(bytesInFlight congestion.ByteCount) bool {
	c.lastInFlight.Store(int64(bytesInFlight))
	c.mu.Lock()
	probe := c.stuckProbeLeft > 0
	c.mu.Unlock()
	if probe {
		return true // 解卡窗口的探测包不受 cwnd 限制
	}
	return bytesInFlight < c.GetCongestionWindow()
}

func (c *adaptiveRateCC) MaybeExitSlowStart() {}

func (c *adaptiveRateCC) OnPacketAcked(n congestion.PacketNumber, acked, prior congestion.ByteCount, t monotime.Time) {
	c.mu.Lock()
	c.lastAckTime = t
	if c.stuckProbeLeft > 0 {
		// ACK 恢复，链路回来了：交还正常 cwnd/pacing，速率由 AIMD 决定
		c.stuckProbeLeft = 0
	}
	c.mu.Unlock()
}

func (c *adaptiveRateCC) OnCongestionEvent(n congestion.PacketNumber, lost, prior congestion.ByteCount) {
}

func (c *adaptiveRateCC) OnRetransmissionTimeout(r bool) {}

func (c *adaptiveRateCC) SetMaxDatagramSize(s congestion.ByteCount) {
	c.mu.Lock()
	c.maxDatagramSize = s
	c.mu.Unlock()
}

func (c *adaptiveRateCC) InSlowStart() bool { return false }
func (c *adaptiveRateCC) InRecovery() bool  { return false }

func (c *adaptiveRateCC) GetCongestionWindow() congestion.ByteCount {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.windowLocked()
}

// OnCongestionEventEx：每个 rateAdaptInterval 调一次 bps。
func (c *adaptiveRateCC) OnCongestionEventEx(priorInFlight congestion.ByteCount, eventTime monotime.Time, acked []congestion.AckedPacketInfo, lost []congestion.LostPacketInfo) {
	var na, nl, ackedBytes uint64
	for _, p := range acked {
		if p.BytesAcked > 0 {
			na++
			ackedBytes += uint64(p.BytesAcked)
		}
	}
	for _, p := range lost {
		if p.BytesLost > 0 {
			nl++
		}
	}
	if na+nl == 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.winStart.IsZero() {
		c.winStart = now
	}
	c.winAck += na
	c.winLost += nl
	c.winAckByte += ackedBytes
	if now.Sub(c.winStart) < rateAdaptInterval {
		return
	}
	tot := c.winAck + c.winLost
	dt := now.Sub(c.winStart).Seconds()
	delivered := float64(c.winAckByte) / dt // bytes/s
	sentRate := float64(c.winSentByte) / dt // bytes/s
	if tot >= rateAdaptMinSample {
		loss := float64(c.winLost) / float64(tot)
		// busy：本窗口确实按 pacing 目标在发（非 app-limited）。
		// 下载结束/请求间隙发的很少，此时 delivered 骤降是"没数据可发"，不能当拥塞。
		busy := sentRate >= c.bps*rateAdaptBusyFrac
		down := loss > rateAdaptHiLoss
		// 排队信号：srtt 超过 2×minRTT 才算队列在堆。
		// 1.5× 对高 RTT（破云 190ms）太敏感：抖到 260-330ms 就判拥塞，bps 反复 3→1→3 锯齿。
		if !down && busy && c.rtt != nil {
			if minRTT, srtt := c.rtt.MinRTT(), c.rtt.SmoothedRTT(); minRTT > 0 && srtt > 2*minRTT {
				down = true
			}
		}
		// 发得出去但投递不回来（链路丢/瓶颈）也视为拥塞。
		// 注意与“本窗口实际发出速率”比而不是与 bps 比：加速期 sent 领先 delivered 约 1 个 RTT，
		// 拿 bps 当基准会在每次爬坡末尾误判 down（实测把 30 砍回 22，多花 ~1s 重爬）。
		if !down && busy && delivered < sentRate*0.65 {
			down = true
		}
		switch {
		case down:
			c.downStreak++
			if c.downStreak <= rateAdaptMaxCuts {
				c.bps *= rateAdaptDown
				// 连续两个窗口都拥塞、且饱和窗口里投递率远低于目标：才直接收到实测投递率附近。
				// 单个窗口投递率受抖动影响大（高 RTT 时尤其），只靠 ×0.85。
				if c.downStreak >= 2 && busy && delivered > 0 && delivered*1.05 < c.bps {
					c.bps = delivered * 1.05
				}
			}
		default:
			c.downStreak = 0
			// 实测投递率已高于 pacing 目标（线路中断后恢复 / ack 集中到达）：直接抬到实测值，别从地板慢慢爬
			if delivered > c.bps {
				c.bps = delivered
			}
			if busy && loss < rateAdaptLoLoss {
				c.bps *= rateAdaptUp
			}
		}
		if c.bps < rateAdaptMinBps {
			c.bps = rateAdaptMinBps
		}
		if c.bps > rateAdaptMaxBps {
			c.bps = rateAdaptMaxBps
		}
		if os.Getenv("XU_AUTO_DEBUG") != "" {
			var srtt time.Duration
			if c.rtt != nil {
				srtt = c.rtt.SmoothedRTT()
			}
			log.Printf("xu rate[dbg]: bps=%.2fMB/s delivered=%.2fMB/s sent=%.2fMB/s busy=%v loss=%.3f down=%v srtt=%v inflight=%d cwnd=%d",
				c.bps/1048576, delivered/1048576, sentRate/1048576, busy, loss, down, srtt.Round(time.Millisecond), c.lastInFlight.Load(), c.windowLocked())
		}
	}
	c.winStart = now
	c.winAck, c.winLost, c.winAckByte, c.winSentByte, c.winSentPkts = 0, 0, 0, 0, 0
}

// checkStuckLocked 解卡看门狗（需持锁调用）。冻结现场：发送端仍在涓流发包但
// ACK 长时间不回、inflight 顶死 cwnd。此时不清 pacing 桶、不放探测包，发送只能
// 等 PTO 自然醒来（srtt 已被拉大 → PTO 越退越长，实测冻结 ~8-10s）。触发后：
// 清 pacing 桶 + 放行 rateStuckProbePackets 个 cwnd 外探测包，每 ackTimeout 至
// 多重置一次；ACK 一恢复（OnPacketAcked）即回到正常路径。不改 bps，误触发代价
// 仅几个探测包，速率回收交给既有 AIMD。
func (c *adaptiveRateCC) checkStuckLocked(sentTime monotime.Time) {
	if c.stuckProbeLeft > 0 {
		return
	}
	if c.lastAckTime.IsZero() || c.lastInFlight.Load() <= int64(c.maxDatagramSize) {
		return
	}
	if sentTime.Sub(c.lastAckTime) <= rateStuckAckTimeout {
		return
	}
	if !c.stuckResetAt.IsZero() && sentTime.Sub(c.stuckResetAt) < rateStuckAckTimeout {
		return
	}
	c.stuckProbeLeft = rateStuckProbePackets
	c.stuckResetAt = sentTime
	c.lastSentTime = monotime.Time(0) // 清 pacing 桶，允许立即发探测
	if os.Getenv("XU_AUTO_DEBUG") != "" {
		var srtt time.Duration
		if c.rtt != nil {
			srtt = c.rtt.SmoothedRTT()
		}
		log.Printf("xu rate[unstuck]: no ack >%v inflight=%d cwnd=%d srtt=%v, reset pacer, %d probe packets",
			rateStuckAckTimeout, c.lastInFlight.Load(), c.windowLocked(), srtt.Round(time.Millisecond), rateStuckProbePackets)
	}
}

func (c *adaptiveRateCC) OnPacketNeutered(pn congestion.PacketNumber)        {}
func (c *adaptiveRateCC) OnPacketsLost(leastUnacked congestion.PacketNumber) {}
func (c *adaptiveRateCC) OnAppLimited(bytesInFlight congestion.ByteCount)    {}
