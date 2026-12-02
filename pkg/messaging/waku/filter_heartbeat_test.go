package waku

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeTicker struct {
	mu      sync.Mutex
	started []time.Duration
	stopped int
	ch      chan struct{}
}

func (f *fakeTicker) new(d time.Duration) (<-chan struct{}, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, d)
	f.ch = make(chan struct{})
	return f.ch, func() {
		f.mu.Lock()
		f.stopped++
		f.mu.Unlock()
	}, nil
}

func (f *fakeTicker) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started), f.stopped
}

func (f *fakeTicker) tick(t *testing.T) {
	f.mu.Lock()
	ch := f.ch
	f.mu.Unlock()
	select {
	case ch <- struct{}{}:
	case <-time.After(time.Second):
		t.Fatal("heartbeat did not take the tick")
	}
}

func TestFilterHeartbeat(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	paused := make(chan bool)
	ticker := &fakeTicker{}
	var pings atomic.Int32
	done := make(chan struct{})

	go func() {
		defer close(done)
		filterHeartbeat(ctx, paused, ticker.new, 3*time.Minute, func() { pings.Add(1) })
	}()

	paused <- false
	require.Never(t, func() bool { s, _ := ticker.counts(); return s > 0 }, 50*time.Millisecond, 5*time.Millisecond)

	paused <- true
	require.Eventually(t, func() bool { s, _ := ticker.counts(); return s == 1 }, time.Second, time.Millisecond)
	require.Equal(t, []time.Duration{3 * time.Minute}, ticker.started)

	paused <- true
	ticker.tick(t)
	ticker.tick(t)
	require.Eventually(t, func() bool { return pings.Load() == 2 }, time.Second, time.Millisecond)
	s, _ := ticker.counts()
	require.Equal(t, 1, s, "a repeated pause must not start a second ticker")

	paused <- false
	require.Eventually(t, func() bool { _, st := ticker.counts(); return st == 1 }, time.Second, time.Millisecond)

	paused <- true
	require.Eventually(t, func() bool { s, _ := ticker.counts(); return s == 2 }, time.Second, time.Millisecond)

	cancel()
	<-done
	_, st := ticker.counts()
	require.Equal(t, 2, st, "stopping the loop must stop the running ticker")
}

func TestFilterHeartbeatStopsWhenPauseChannelCloses(t *testing.T) {
	paused := make(chan bool)
	ticker := &fakeTicker{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		filterHeartbeat(context.Background(), paused, ticker.new, time.Minute, func() {})
	}()
	paused <- true
	require.Eventually(t, func() bool { s, _ := ticker.counts(); return s == 1 }, time.Second, time.Millisecond)
	close(paused)
	<-done
	_, st := ticker.counts()
	require.Equal(t, 1, st)
}

func TestRealTimeTicker(t *testing.T) {
	ticks, stop, err := newRealTimeTicker(20 * time.Millisecond)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		select {
		case <-ticks:
		case <-time.After(time.Second):
			t.Fatal("no tick")
		}
	}
	stop()
	stop()
}
