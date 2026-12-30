package rpclimiter

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func setupTest() (*InMemRequestsMapStorage, RequestLimiter) {
	storage := NewInMemRequestsMapStorage()
	rl := NewRequestLimiter(storage)
	return storage, rl
}

func TestSetLimit(t *testing.T) {
	storage, rl := setupTest()

	// Define test inputs
	tag := "testTag"
	maxRequests := 10
	interval := time.Second

	// Call the SetLimit method
	err := rl.SetLimit(tag, maxRequests, interval)
	require.NoError(t, err)

	// Verify that the data was saved to storage correctly
	data, err := storage.Get(tag)
	require.NoError(t, err)
	require.Equal(t, tag, data.Tag)
	require.Equal(t, interval, data.Period)
	require.Equal(t, maxRequests, data.MaxReqs)
	require.Equal(t, 0, data.NumReqs)
}

func TestGetLimit(t *testing.T) {
	storage, rl := setupTest()

	// Define test inputs
	data := &LimitData{
		Tag:     "testTag",
		Period:  time.Second,
		MaxReqs: 10,
		NumReqs: 1,
	}
	err := storage.Set(data)
	require.NoError(t, err)

	// Call the GetLimit method
	ret, err := rl.GetLimit(data.Tag)
	require.NoError(t, err)

	// Verify the returned data
	require.Equal(t, data, ret)
}

func TestDeleteLimit(t *testing.T) {
	storage, rl := setupTest()

	// Define test inputs
	tag := "testTag"
	data := &LimitData{
		Tag:     tag,
		Period:  time.Second,
		MaxReqs: 10,
		NumReqs: 1,
	}
	err := storage.Set(data)
	require.NoError(t, err)

	// Call the DeleteLimit method
	err = rl.DeleteLimit(tag)
	require.NoError(t, err)

	// Verify that the data was deleted from storage
	limit, _ := storage.Get(tag)
	require.Nil(t, limit)

	// Test double delete
	err = rl.DeleteLimit(tag)
	require.NoError(t, err)
}

func TestAllowWithinPeriod(t *testing.T) {
	storage, rl := setupTest()

	// Define test inputs
	tag := "testTag"
	maxRequests := 10
	interval := time.Second

	// Set up the storage with test data
	data := &LimitData{
		Tag:       tag,
		Period:    interval,
		CreatedAt: time.Now(),
		MaxReqs:   maxRequests,
	}
	err := storage.Set(data)
	require.NoError(t, err)

	// Call the Allow method
	for i := 0; i < maxRequests; i++ {
		allow, err := rl.Allow(tag)
		require.NoError(t, err)

		// Verify the result
		require.True(t, allow)
	}

	// Call the Allow method again
	allow, err := rl.Allow(tag)
	require.ErrorIs(t, err, ErrRequestsOverLimit)
	require.False(t, allow)
}

func TestAllowWhenPeriodPassed(t *testing.T) {
	storage, rl := setupTest()

	// Define test inputs
	tag := "testTag"
	maxRequests := 10
	interval := time.Second

	// Set up the storage with test data
	data := &LimitData{
		Tag:       tag,
		Period:    interval,
		CreatedAt: time.Now().Add(-interval),
		MaxReqs:   maxRequests,
		NumReqs:   maxRequests,
	}
	err := storage.Set(data)
	require.NoError(t, err)

	// Call the Allow method
	allow, err := rl.Allow(tag)
	require.NoError(t, err)

	// Verify the result
	require.True(t, allow)
}

func TestAllowRestrictInfinitelyWhenLimitReached(t *testing.T) {
	storage, rl := setupTest()

	// Define test inputs
	tag := "testTag"
	maxRequests := 10

	// Set up the storage with test data
	data := &LimitData{
		Tag:       tag,
		Period:    LimitInfinitely,
		CreatedAt: time.Now(),
		MaxReqs:   maxRequests,
		NumReqs:   maxRequests,
	}
	err := storage.Set(data)
	require.NoError(t, err)

	// Call the Allow method
	allow, err := rl.Allow(tag)
	require.ErrorIs(t, err, ErrRequestsOverLimit)

	// Verify the result
	require.False(t, allow)
}

func TestAllowWhenLimitNotReachedForInfinitePeriod(t *testing.T) {
	storage, rl := setupTest()

	// Define test inputs
	tag := "testTag"
	maxRequests := 10

	// Set up the storage with test data
	data := &LimitData{
		Tag:       tag,
		Period:    LimitInfinitely,
		CreatedAt: time.Now(),
		MaxReqs:   maxRequests,
		NumReqs:   maxRequests - 1,
	}
	err := storage.Set(data)
	require.NoError(t, err)

	// Call the Allow method
	allow, err := rl.Allow(tag)
	require.NoError(t, err)

	// Verify the result
	require.True(t, allow)
}

func TestRPCRpsLimiterStartReleasesWaitingCallersOnTick(t *testing.T) {
	waitCh := make(chan uint64, 1)
	rl := &RPCRpsLimiter{
		uuid:                     uuid.New(),
		maxRequestsPerSecond:     1,
		requestsMadeWithinSecond: 1,
		callersOnWaitForRequests: []callerOnWait{
			{requests: 1, granted: waitCh},
		},
		quit: make(chan struct{}),
	}

	rl.start()
	defer rl.Stop()

	select {
	case <-waitCh:
	case <-time.After(2 * tickerInterval):
		t.Fatal("limiter did not release callers after tick")
	}
}

func TestRPCRpsLimiterCancelsQueuedRequest(t *testing.T) {
	limiter := &RPCRpsLimiter{maxRequestsPerSecond: 1, quit: make(chan struct{})}
	defer limiter.Stop()
	require.NoError(t, limiter.WaitForRequestsAvailability(context.Background(), 1))

	waitUntilQueued := func() {
		require.Eventually(t, func() bool {
			limiter.mu.Lock()
			defer limiter.mu.Unlock()
			return len(limiter.callersOnWaitForRequests) == 1
		}, 2*time.Second, time.Millisecond)
	}
	waitForResult := func(result <-chan error) error {
		t.Helper()
		select {
		case err := <-result:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal("rate-limit waiter did not return")
			return nil
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- limiter.WaitForRequestsAvailability(ctx, 1) }()
	waitUntilQueued()
	cancel()
	require.ErrorIs(t, waitForResult(result), context.Canceled)
	limiter.mu.Lock()
	queued := len(limiter.callersOnWaitForRequests)
	limiter.mu.Unlock()
	require.Zero(t, queued)

	go func() { result <- limiter.WaitForRequestsAvailability(context.Background(), 1) }()
	waitUntilQueued()
	limiter.onTick()
	require.NoError(t, waitForResult(result))

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go func() { result <- limiter.WaitForRequestsAvailability(ctx, 1) }()
	waitUntilQueued()
	cancel()
	ticked := make(chan struct{})
	go func() {
		limiter.onTick()
		close(ticked)
	}()
	require.ErrorIs(t, waitForResult(result), context.Canceled)
	select {
	case <-ticked:
	case <-time.After(2 * time.Second):
		t.Fatal("rate limiter blocked while granting a cancelled request")
	}
}

func TestRPCRpsLimiterRefundsPermitWhenCancelRacesGrant(t *testing.T) {
	for i := 0; i < 50; i++ {
		limiter := &RPCRpsLimiter{maxRequestsPerSecond: 1, requestsMadeWithinSecond: 1, quit: make(chan struct{})}

		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() { result <- limiter.WaitForRequestsAvailability(ctx, 1) }()
		require.Eventually(t, func() bool {
			limiter.mu.Lock()
			defer limiter.mu.Unlock()
			return len(limiter.callersOnWaitForRequests) == 1
		}, 2*time.Second, time.Millisecond)

		// The grant and the cancellation land together.
		limiter.onTick()
		cancel()
		err := <-result

		limiter.mu.Lock()
		made := limiter.requestsMadeWithinSecond
		limiter.mu.Unlock()
		if err != nil {
			require.ErrorIs(t, err, context.Canceled)
			require.Zero(t, made, "unused permit must be refunded")
		} else {
			require.Equal(t, 1, made)
		}
		close(limiter.quit)
	}
}

func TestRPCRpsLimiterDoesNotRefundIntoLaterWindow(t *testing.T) {
	limiter := &RPCRpsLimiter{maxRequestsPerSecond: 2, quit: make(chan struct{})}
	defer limiter.Stop()

	limiter.mu.Lock()
	limiter.requestsMadeWithinSecond = 1
	window := limiter.window
	limiter.mu.Unlock()

	limiter.onTick() // new window
	limiter.mu.Lock()
	limiter.requestsMadeWithinSecond = 1 // another caller's permit
	limiter.mu.Unlock()

	limiter.refund(window, 1)
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	require.Equal(t, 1, limiter.requestsMadeWithinSecond)
}

func TestRPCRpsLimiterRefundNeverGoesBelowZero(t *testing.T) {
	limiter := &RPCRpsLimiter{maxRequestsPerSecond: 1, quit: make(chan struct{})}
	defer limiter.Stop()
	limiter.refund(limiter.window, 1) // refund below zero is clamped
	require.Zero(t, limiter.requestsMadeWithinSecond)
}
