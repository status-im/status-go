package waku

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/panics"
)

// filterHeartbeatInterval stays under the fleet's 300 s filter subscription
// lifetime with room for the ±60 s drift of a timer that only fires on wakes.
const filterHeartbeatInterval = 180 * time.Second

type realTimeTickerFunc func(time.Duration) (<-chan struct{}, func(), error)

// runFilterHeartbeat pings the filter peers on a real-time clock while the
// service is paused. go-waku's own ping loop uses a monotonic timer that stops
// while the phone is suspended, so it misses the subscription lifetime.
func (w *Waku) runFilterHeartbeat() {
	defer panics.LogOnPanic()
	defer w.wg.Done()

	sub := w.PauseBroadcaster.Subscribe()
	defer sub.Unsubscribe()

	var warnOnce sync.Once
	filterHeartbeat(w.ctx, sub.C(), func(d time.Duration) (<-chan struct{}, func(), error) {
		ticks, stop, err := newRealTimeTicker(d)
		if err != nil {
			warnOnce.Do(func() { w.logger.Warn("filter heartbeat: no real-time ticker, retrying on next pause", zap.Error(err)) })
		}
		return ticks, stop, err
	}, filterHeartbeatInterval, w.pingFilterPeers)
}

func (w *Waku) pingFilterPeers() {
	pingIfOnline(w.onlineChecker.IsOnline, func() {
		if ln := w.node.FilterLightnode(); ln != nil {
			ln.PingPeers()
		}
	})
}

func pingIfOnline(online func() bool, ping func()) {
	if online() {
		ping()
	}
}

func filterHeartbeat(ctx context.Context, paused <-chan bool, newTicker realTimeTickerFunc, interval time.Duration, ping func()) {
	var ticks <-chan struct{}
	var stop func()
	stopTicker := func() {
		if stop != nil {
			stop()
		}
		ticks, stop = nil, nil
	}
	defer stopTicker()

	for {
		select {
		case <-ctx.Done():
			return
		case p, ok := <-paused:
			if !ok {
				return
			}
			if !p {
				stopTicker()
				continue
			}
			if stop != nil {
				continue
			}
			// The last ping before the pause can be up to a ping interval old.
			ping()
			t, s, err := newTicker(interval)
			if err == nil {
				ticks, stop = t, s
			}
		case <-ticks:
			ping()
		}
	}
}
