package waku

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
)

type fakeTicker struct {
	mu      sync.Mutex
	started []time.Duration
	stopped int
	ch      chan struct{}
	err     error
}

func (f *fakeTicker) new(d time.Duration) (<-chan struct{}, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.started = append(f.started, d)
	if f.err != nil {
		return nil, nil, f.err
	}
	f.ch = make(chan struct{})
	return f.ch, func() {
		f.mu.Lock()
		f.stopped++
		f.mu.Unlock()
	}, nil
}

func (f *fakeTicker) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.started)
}

func (f *fakeTicker) stopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}

type FilterHeartbeatSuite struct {
	suite.Suite
	cancel context.CancelFunc
	paused chan bool
	ticker *fakeTicker
	pings  atomic.Int32
	done   chan struct{}
}

func TestFilterHeartbeatSuite(t *testing.T) {
	suite.Run(t, new(FilterHeartbeatSuite))
}

func (s *FilterHeartbeatSuite) SetupTest() {
	var ctx context.Context
	ctx, s.cancel = context.WithCancel(context.Background())
	s.paused = make(chan bool)
	s.ticker = &fakeTicker{}
	s.pings.Store(0)
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		filterHeartbeat(ctx, s.paused, s.ticker.new, 3*time.Minute, func() { s.pings.Add(1) })
	}()
}

func (s *FilterHeartbeatSuite) TearDownTest() {
	s.cancel()
	<-s.done
}

func (s *FilterHeartbeatSuite) tick() {
	s.ticker.mu.Lock()
	ch := s.ticker.ch
	s.ticker.mu.Unlock()
	select {
	case ch <- struct{}{}:
	case <-time.After(time.Second):
		s.FailNow("heartbeat did not take the tick")
	}
}

func (s *FilterHeartbeatSuite) waitStarted(n int) {
	ft := s.ticker
	s.Eventually(func() bool { return ft.startCount() == n }, time.Second, time.Millisecond)
}

func (s *FilterHeartbeatSuite) TestNoTickerWhileResumed() {
	s.paused <- false
	ft := s.ticker
	s.Never(func() bool { return ft.startCount() > 0 }, 50*time.Millisecond, 5*time.Millisecond)
	s.Equal(int32(0), s.pings.Load())
}

func (s *FilterHeartbeatSuite) TestPingsOnceOnPause() {
	s.paused <- true
	s.waitStarted(1)
	s.Equal(int32(1), s.pings.Load())
	s.paused <- true
	s.paused <- false
	ft := s.ticker
	s.Eventually(func() bool { return ft.stopCount() == 1 }, time.Second, time.Millisecond)
	s.Equal(int32(1), s.pings.Load(), "a repeated pause must not ping again")
}

func (s *FilterHeartbeatSuite) TestPingsOnTicksWhilePaused() {
	s.paused <- true
	s.waitStarted(1)
	s.ticker.mu.Lock()
	s.Equal([]time.Duration{3 * time.Minute}, s.ticker.started)
	s.ticker.mu.Unlock()

	s.paused <- true
	s.tick()
	s.tick()
	pings := &s.pings
	s.Eventually(func() bool { return pings.Load() == 3 }, time.Second, time.Millisecond)
	s.Equal(1, s.ticker.startCount(), "a repeated pause must not start a second ticker")
}

func (s *FilterHeartbeatSuite) TestResumeStopsAndPauseRestarts() {
	s.paused <- true
	s.waitStarted(1)
	s.paused <- false
	ft := s.ticker
	s.Eventually(func() bool { return ft.stopCount() == 1 }, time.Second, time.Millisecond)
	s.paused <- true
	s.waitStarted(2)
}

func (s *FilterHeartbeatSuite) TestStopStopsRunningTicker() {
	s.paused <- true
	s.waitStarted(1)
	s.cancel()
	<-s.done
	s.Equal(1, s.ticker.stopCount())
}

func (s *FilterHeartbeatSuite) TestPauseChannelCloseStops() {
	s.paused <- true
	s.waitStarted(1)
	close(s.paused)
	<-s.done
	s.Equal(1, s.ticker.stopCount())
}

func (s *FilterHeartbeatSuite) TestTickerErrorRetriedOnNextPause() {
	s.ticker.mu.Lock()
	s.ticker.err = errors.New("no timerfd")
	s.ticker.mu.Unlock()
	s.paused <- true
	s.waitStarted(1)
	s.paused <- false
	s.paused <- true
	s.waitStarted(2)
	s.Equal(int32(2), s.pings.Load())
}

type PingIfOnlineSuite struct {
	suite.Suite
}

func TestPingIfOnlineSuite(t *testing.T) {
	suite.Run(t, new(PingIfOnlineSuite))
}

func (s *PingIfOnlineSuite) TestPingsWhenOnline() {
	pinged := false
	pingIfOnline(func() bool { return true }, func() { pinged = true })
	s.True(pinged)
}

func (s *PingIfOnlineSuite) TestSkipsWhenOffline() {
	pinged := false
	pingIfOnline(func() bool { return false }, func() { pinged = true })
	s.False(pinged)
}

type RealTimeTickerSuite struct {
	suite.Suite
}

func TestRealTimeTickerSuite(t *testing.T) {
	suite.Run(t, new(RealTimeTickerSuite))
}

func (s *RealTimeTickerSuite) TestTicks() {
	ticks, stop, err := newRealTimeTicker(20 * time.Millisecond)
	if !realTimeTickerSupported {
		s.Error(err)
		return
	}
	s.Require().NoError(err)
	for i := 0; i < 2; i++ {
		select {
		case <-ticks:
		case <-time.After(time.Second):
			s.FailNow("no tick")
		}
	}
	stop()
	stop()
}
