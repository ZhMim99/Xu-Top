package client

import (
	"context"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/quic-go"

	"xu/internal/proto"
)

const (
	autoSampleEvery = 2 * time.Second
	autoProbeEvery  = 50 * time.Millisecond
	autoSamples     = 10 // 滑动窗口 20 秒
	autoHoldFor     = 2 * time.Minute
	autoMinProbes   = 200
	autoMinLost     = 8
	// 实测这条线路 QUIC 约 1.4MB/s、udpfec 约 3-4.6MB/s：FEC 修复掉丢包后
	// BBR 才能跑起来，2% 阈值是有收益的，保持不变。
	autoRiseLoss = 0.02

	// 切到 udpfec 后的存活探测：服务端对 auto 连接照常回显 DATAGRAM 探测。
	// 连续 fecWatchMiss 收不到回显即判死，主动回退 QUIC 并冷却 fecFailBackoff。
	fecWatchEvery  = 1 * time.Second
	fecWatchMiss   = 8 * time.Second
	fecFailBackoff = 15 * time.Minute
)

// probeCounts 是最新一次回显时刻的累计快照，三个值时间上一致，不受在途包影响。
type probeCounts struct{ sent, peerGot, echoed uint32 }

type probeTracker struct {
	mu   sync.Mutex
	last probeCounts
}

func (t *probeTracker) add(p proto.Probe) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// 回显可能乱序。只有服务端累计收到数前进时，才把它计为一条新的回显；
	// 否则迟到的低序号回显会被误算成下行丢包。
	if p.Received <= t.last.peerGot {
		return
	}
	t.last.peerGot = p.Received
	t.last.echoed++
	// Received 也是服务端确认已发出的下界；Seq 覆盖“已发出但服务端未收到”的包。
	t.last.sent = max(t.last.sent, p.Seq, p.Received)
}

func (t *probeTracker) snapshot() probeCounts {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last
}

// lossStat 是一个方向上的应收数与丢失数。
type lossStat struct{ sent, lost uint32 }

func (l lossStat) rate() float64 { return float64(l.lost) / float64(max(l.sent, 1)) }
func (l lossStat) high() bool {
	return l.sent >= autoMinProbes && l.lost >= autoMinLost && l.rate() >= autoRiseLoss
}

func stat(sent, got uint32) lossStat {
	if got > sent {
		got = sent
	}
	return lossStat{sent, sent - got}
}

// lossWindow 保存最近 autoSamples+1 个快照。
type lossWindow struct {
	snaps      []probeCounts
	lastSwitch time.Time
}

// next 返回上下行丢包，以及是否应升级到 UDPFEC。
func (w *lossWindow) next(now time.Time, c probeCounts) (up, down lossStat, upgrade bool) {
	w.snaps = append(w.snaps, c)
	if len(w.snaps) > autoSamples+1 {
		w.snaps = w.snaps[1:]
	}
	first := w.snaps[0]
	up = stat(c.sent-first.sent, c.peerGot-first.peerGot)
	down = stat(c.peerGot-first.peerGot, c.echoed-first.echoed)
	held := !w.lastSwitch.IsZero() && now.Sub(w.lastSwitch) < autoHoldFor
	return up, down, !held && (up.high() || down.high())
}

func (c *Client) monitor(ctx context.Context, initial *quic.Conn, initialFEC bool, seq uint64) {
	if initialFEC {
		return // UDPFEC 下看不到修复前丢包；重连回 QUIC 后重新测量。
	}
	conn := initial
	var window lossWindow
	var tracker probeTracker
	var seqNo atomic.Uint32
	began, warned := time.Now(), false
	ticker := time.NewTicker(autoSampleEvery)
	defer ticker.Stop()
	var stopProbe context.CancelFunc
	startProbe := func() {
		probeCtx, cancel := context.WithCancel(ctx)
		stopProbe = cancel
		go func() {
			t := time.NewTicker(autoProbeEvery)
			defer t.Stop()
			for {
				select {
				case <-probeCtx.Done():
					return
				case <-conn.Context().Done():
					return
				case <-t.C:
					_ = conn.SendDatagram(proto.EncodeProbe(proto.Probe{Seq: seqNo.Add(1)}))
				}
			}
		}()
		go func() {
			for {
				b, err := conn.ReceiveDatagram(probeCtx)
				if err != nil {
					return
				}
				if p, ok := proto.DecodeProbe(b); ok {
					tracker.add(p)
				}
			}
		}()
	}
	startProbe()
	defer func() {
		if stopProbe != nil {
			stopProbe()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.Context().Done():
			return // 重连后的会话重新启动监控
		case <-ticker.C:
		}
		counts := tracker.snapshot()
		if counts.sent == 0 {
			if !warned && time.Since(began) > 15*time.Second {
				warned = true
				log.Printf("xu auto: no probe replies (server older than v0.7.2?), staying on quic")
			}
			continue
		}
		up, down, upgrade := window.next(time.Now(), counts)
		if !upgrade || c.fecBlocked() {
			continue
		}
		mode, want := "udpfec", true
		log.Printf("xu auto: loss up %.1f%% down %.1f%%, negotiating %s", 100*up.rate(), 100*down.rate(), mode)
		// 新会话握手期间停止旧 QUIC 探测，避免两条通道同时占用高丢包线路。
		stopProbe()
		next, err := c.negotiate(ctx, conn, want)
		if err != nil {
			startProbe()                   // 切换失败后继续测量，保持当前通道。
			window.lastSwitch = time.Now() // 失败也退避，防止打摆子
			window.snaps = nil
			log.Printf("xu auto: switch to %s failed, keeping current transport: %v", mode, err)
			continue
		}
		c.mu.Lock()
		if c.conn != conn || c.seq != seq {
			c.mu.Unlock()
			next.CloseWithError(0, "superseded auto session")
			return
		}
		c.seq++
		c.conn, c.mode, c.fecCap = next, mode, true
		seq = c.seq
		c.mu.Unlock()
		log.Printf("xu auto: transport=%s (old live streams stay connected)", mode)
		// FEC 会话不再测量丢包（修复后看不到真实丢包），但仍做存活探测：
		// 通道失灵时快速回退 QUIC，而不是等 15s 握手超时后才重连。
		go c.watchFEC(ctx, next)
		return
	}
}

// watchFEC 在切到 udpfec 后每秒发一条 DATAGRAM 探测并等待回显。
// 连续 fecWatchMiss 秒没有回显即认定该通道已不可用：resetSession（会记录退避）
// 并关闭连接，下一条请求自动回到 QUIC。任何 echo 都说明双向通道仍通。
func (c *Client) watchFEC(ctx context.Context, conn *quic.Conn) {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	lastEcho := time.Now()
	go func() {
		for {
			b, err := conn.ReceiveDatagram(wctx)
			if err != nil {
				return
			}
			if _, ok := proto.DecodeProbe(b); ok {
				mu.Lock()
				lastEcho = time.Now()
				mu.Unlock()
			}
		}
	}()
	t := time.NewTicker(fecWatchEvery)
	defer t.Stop()
	var seq atomic.Uint32
	for {
		select {
		case <-wctx.Done():
			return
		case <-conn.Context().Done():
			return
		case <-t.C:
		}
		_ = conn.SendDatagram(proto.EncodeProbe(proto.Probe{Seq: seq.Add(1)}))
		mu.Lock()
		idle := time.Since(lastEcho)
		mu.Unlock()
		if os.Getenv("XU_AUTO_DEBUG") != "" {
			st := conn.ConnectionStats()
			log.Printf("xu auto[dbg]: fec sent=%d recv=%d lost=%d rtt=%s cwnd=%d echoIdle=%s", st.PacketsSent, st.PacketsReceived, st.PacketsLost, st.SmoothedRTT.Round(time.Millisecond), st.CongestionWindow, idle.Round(time.Millisecond))
		}
		if idle > fecWatchMiss {
			st := conn.ConnectionStats()
			log.Printf("xu auto[dbg]: silent fec conn stats sent=%d recv=%d lost=%d rtt=%s cwnd=%d", st.PacketsSent, st.PacketsReceived, st.PacketsLost, st.SmoothedRTT.Round(time.Millisecond), st.CongestionWindow)
			if c.resetSession(conn) {
				log.Printf("xu auto: udpfec session silent for %s, falling back to quic (cooldown %s)", idle.Round(time.Second), fecFailBackoff)
			}
			return
		}
	}
}

// negotiate 先在新通道完成 QUIC+TLS+PSK，再通过旧通道明确确认，最后原子替换。
// 任一步失败都不会动现有会话。
func (c *Client) negotiate(ctx context.Context, old *quic.Conn, fec bool) (*quic.Conn, error) {
	next, err := c.connect(ctx, fec)
	if err != nil {
		return nil, err
	}
	st, err := old.OpenStreamSync(ctx)
	if err == nil {
		st.SetDeadline(time.Now().Add(5 * time.Second))
		if err = proto.WriteSwitch(st, fec); err == nil {
			err = proto.ReadSwitchAck(st)
		}
		st.Close()
	}
	if err != nil {
		next.CloseWithError(0, "switch not confirmed")
		return nil, err
	}
	return next, nil
}
