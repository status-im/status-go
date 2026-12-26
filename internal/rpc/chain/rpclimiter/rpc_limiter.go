package rpclimiter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/pausable"
)

const (
	defaultMaxRequestsPerSecond = 50
	minRequestsPerSecond        = 20
	requestsPerSecondStep       = 10

	tickerInterval  = 1 * time.Second
	LimitInfinitely = 0
)

var (
	ErrRequestsOverLimit = errors.New("number of requests over limit")
	errLimiterStopped    = errors.New("RPC rate limiter stopped")
)

type callerOnWait struct {
	requests int
	// granted receives the id of the window that charged the permit.
	granted chan uint64
}

type LimitsStorage interface {
	Get(tag string) (*LimitData, error)
	Set(data *LimitData) error
	Delete(tag string) error
}

type InMemRequestsMapStorage struct {
	data sync.Map
}

func NewInMemRequestsMapStorage() *InMemRequestsMapStorage {
	return &InMemRequestsMapStorage{}
}

func (s *InMemRequestsMapStorage) Get(tag string) (*LimitData, error) {
	data, ok := s.data.Load(tag)
	if !ok {
		return nil, nil
	}

	return data.(*LimitData), nil
}

func (s *InMemRequestsMapStorage) Set(data *LimitData) error {
	if data == nil {
		return fmt.Errorf("data is nil")
	}

	s.data.Store(data.Tag, data)
	return nil
}

func (s *InMemRequestsMapStorage) Delete(tag string) error {
	s.data.Delete(tag)
	return nil
}

type LimitData struct {
	Tag       string
	CreatedAt time.Time
	Period    time.Duration
	MaxReqs   int
	NumReqs   int
}

type RequestLimiter interface {
	SetLimit(tag string, maxRequests int, interval time.Duration) error
	GetLimit(tag string) (*LimitData, error)
	DeleteLimit(tag string) error
	Allow(tag string) (bool, error)
}

type RPCRequestLimiter struct {
	storage LimitsStorage
	mu      sync.Mutex
}

func NewRequestLimiter(storage LimitsStorage) *RPCRequestLimiter {
	return &RPCRequestLimiter{
		storage: storage,
	}
}

func (rl *RPCRequestLimiter) SetLimit(tag string, maxRequests int, interval time.Duration) error {
	err := rl.saveToStorage(tag, maxRequests, interval, 0, time.Now())
	if err != nil {
		logutils.ZapLogger().Error("Failed to save request data to storage", zap.Error(err))
		return err
	}

	return nil
}

func (rl *RPCRequestLimiter) GetLimit(tag string) (*LimitData, error) {
	data, err := rl.storage.Get(tag)
	if err != nil {
		return nil, err
	}

	return data, nil
}

func (rl *RPCRequestLimiter) DeleteLimit(tag string) error {
	err := rl.storage.Delete(tag)
	if err != nil {
		logutils.ZapLogger().Error("Failed to delete request data from storage", zap.Error(err))
		return err
	}

	return nil
}

func (rl *RPCRequestLimiter) saveToStorage(tag string, maxRequests int, interval time.Duration, numReqs int, timestamp time.Time) error {
	data := &LimitData{
		Tag:       tag,
		CreatedAt: timestamp,
		Period:    interval,
		MaxReqs:   maxRequests,
		NumReqs:   numReqs,
	}

	err := rl.storage.Set(data)
	if err != nil {
		logutils.ZapLogger().Error("Failed to save request data to storage", zap.Error(err))
		return err
	}

	return nil
}

func (rl *RPCRequestLimiter) Allow(tag string) (bool, error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	data, err := rl.storage.Get(tag)
	if err != nil {
		return true, err
	}

	if data == nil {
		return true, nil
	}

	// Check if the interval has passed and reset the number of requests
	if time.Since(data.CreatedAt) >= data.Period && data.Period.Milliseconds() != LimitInfinitely {
		err = rl.saveToStorage(tag, data.MaxReqs, data.Period, 0, time.Now())
		if err != nil {
			return true, err
		}

		return true, nil
	}

	// Check if a number of requests is over the limit within the interval
	if time.Since(data.CreatedAt) < data.Period || data.Period.Milliseconds() == LimitInfinitely {
		if data.NumReqs >= data.MaxReqs {
			logutils.ZapLogger().Info("Number of requests over limit",
				zap.String("tag", tag),
				zap.Int("numReqs", data.NumReqs),
				zap.Int("maxReqs", data.MaxReqs),
				zap.Duration("period", data.Period),
				zap.Time("createdAt", data.CreatedAt.UTC()))
			return false, ErrRequestsOverLimit
		}

		return true, rl.saveToStorage(tag, data.MaxReqs, data.Period, data.NumReqs+1, data.CreatedAt)
	}

	// Reset the number of requests if the interval has passed
	return true, rl.saveToStorage(tag, data.MaxReqs, data.Period, 0, time.Now()) // still allow the request if failed to save as not critical
}

type RPCRpsLimiter struct {
	uuid uuid.UUID

	mu                       sync.Mutex
	maxRequestsPerSecond     int
	requestsMadeWithinSecond int
	window                   uint64
	callersOnWaitForRequests []callerOnWait
	quit                     chan struct{}

	pauseBroadcaster *pausable.PauseBroadcaster
}

// NewRPCRpsLimiter creates a rate limiter. pauseBroadcaster (owned by the rpc.Client) that lets
// the limiter stop its 1s ticker while the app is backgrounded — RPC traffic is paused then.
func NewRPCRpsLimiter(pauseBroadcaster *pausable.PauseBroadcaster) *RPCRpsLimiter {

	limiter := RPCRpsLimiter{
		uuid:                 uuid.New(),
		maxRequestsPerSecond: defaultMaxRequestsPerSecond,
		quit:                 make(chan struct{}),
		pauseBroadcaster:     pauseBroadcaster,
	}

	limiter.start()

	return &limiter
}

func (rl *RPCRpsLimiter) ReduceLimit() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.maxRequestsPerSecond <= minRequestsPerSecond {
		return
	}
	rl.maxRequestsPerSecond = rl.maxRequestsPerSecond - requestsPerSecondStep
}

func (rl *RPCRpsLimiter) start() {
	go func() {
		defer panics.LogOnPanic()

		var pauseCh <-chan bool
		if rl.pauseBroadcaster != nil {
			sub := rl.pauseBroadcaster.Subscribe()
			defer sub.Unsubscribe()
			pauseCh = sub.C()
		} else {
			ch := make(chan bool, 1)
			ch <- false
			pauseCh = ch
		}

		pt := pausable.NewPausableTicker(pausable.PausableTickerConfig{
			Interval: tickerInterval,
			OnTick: func() {
				rl.onTick()
			},
			OnPauseChanged: func(paused bool) {
				if paused {
					rl.releaseAllWaiters()
				}
			},
		}, pauseCh)
		pt.Run(rl.quit)
	}()
}

func (rl *RPCRpsLimiter) releaseAllWaiters() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	for _, waiter := range rl.callersOnWaitForRequests {
		rl.requestsMadeWithinSecond += waiter.requests
		waiter.granted <- rl.window
	}
	rl.callersOnWaitForRequests = nil
}

func (rl *RPCRpsLimiter) onTick() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.requestsMadeWithinSecond = 0
	rl.window++
	remaining := rl.callersOnWaitForRequests[:0]
	for _, waiter := range rl.callersOnWaitForRequests {
		if rl.requestsMadeWithinSecond+waiter.requests > rl.maxRequestsPerSecond {
			remaining = append(remaining, waiter)
			continue
		}
		rl.requestsMadeWithinSecond += waiter.requests
		waiter.granted <- rl.window
	}
	clear(rl.callersOnWaitForRequests[len(remaining):])
	rl.callersOnWaitForRequests = remaining
}

func (rl *RPCRpsLimiter) Stop() {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	close(rl.quit)
	rl.callersOnWaitForRequests = nil
}

// refund returns an unused permit, only if the window that charged it is still current.
func (rl *RPCRpsLimiter) refund(window uint64, requests int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if window != rl.window {
		return
	}
	rl.requestsMadeWithinSecond = max(0, rl.requestsMadeWithinSecond-requests)
}

func (rl *RPCRpsLimiter) WaitForRequestsAvailability(ctx context.Context, requests int) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	rl.mu.Lock()
	select {
	case <-rl.quit:
		rl.mu.Unlock()
		return errLimiterStopped
	default:
	}
	if requests > rl.maxRequestsPerSecond {
		rl.mu.Unlock()
		return ErrRequestsOverLimit
	}
	if rl.requestsMadeWithinSecond+requests <= rl.maxRequestsPerSecond {
		rl.requestsMadeWithinSecond += requests
		window := rl.window
		rl.mu.Unlock()
		if err := ctx.Err(); err != nil {
			rl.refund(window, requests)
			return err
		}
		return nil
	}
	waiter := callerOnWait{
		requests: requests,
		granted:  make(chan uint64, 1),
	}
	rl.callersOnWaitForRequests = append(rl.callersOnWaitForRequests, waiter)
	rl.mu.Unlock()

	select {
	case window := <-waiter.granted:
		if err := ctx.Err(); err != nil {
			rl.refund(window, requests)
			return err
		}
		return nil
	case <-ctx.Done():
		rl.mu.Lock()
		queued := len(rl.callersOnWaitForRequests)
		rl.callersOnWaitForRequests = slices.DeleteFunc(rl.callersOnWaitForRequests, func(queued callerOnWait) bool {
			return queued.granted == waiter.granted
		})
		stillQueued := len(rl.callersOnWaitForRequests) < queued
		rl.mu.Unlock()
		if !stillQueued {
			// Not queued anymore: either a permit was granted while we were cancelled
			// (the channel holds it), or the limiter stopped.
			select {
			case window := <-waiter.granted:
				rl.refund(window, requests)
			default:
			}
		}
		return ctx.Err()
	case <-rl.quit:
		return errLimiterStopped
	}
}
