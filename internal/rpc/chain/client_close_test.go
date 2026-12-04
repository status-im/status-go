package chain

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// A logout closes the chain clients: an in-flight call on an unresponsive provider must not hold Close
// until the provider's request times out.
func TestClient_CloseCancelsInFlightCall(t *testing.T) {
	client, ethClients, cleanup := setupClientTest(t)
	defer cleanup()

	started := make(chan struct{})
	last := len(ethClients) - 1
	for i, ethCl := range ethClients {
		ethCl.EXPECT().Close().AnyTimes()
		if i != last {
			ethCl.EXPECT().BlockNumber(gomock.Any()).Return(uint64(0), errors.New("provider down")).AnyTimes()
			continue
		}
		// The last provider runs outside the circuit breaker's hystrix wrapper, so nothing but the
		// request's own context can end it early. It stays unresponsive until that context is done,
		// or until the provider timeout.
		ethCl.EXPECT().BlockNumber(gomock.Any()).DoAndReturn(func(ctx context.Context) (uint64, error) {
			close(started)
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(10 * time.Second):
				return 0, context.DeadlineExceeded
			}
		}).Times(1)
	}

	go func() { _, _ = client.BlockNumber(context.Background()) }()
	<-started

	closed := make(chan struct{})
	go func() {
		client.Close()
		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close waited for the in-flight call to time out")
	}
	require.True(t, client.closed.Load())
}
