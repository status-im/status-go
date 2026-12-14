package adapters

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
)

func TestConnectionStatusSubscriptionUnsubscribeStopsBridge(t *testing.T) {
	before := runtime.NumGoroutine()

	s := wakutypes.NewConnStatusSubscription()
	sub := NewConnectionStatusSubscription(s)

	require.True(t, s.Send(wakutypes.ConnStatus{IsOnline: true}))
	require.Eventually(t, func() bool { return len(s.C) == 0 }, time.Second, time.Millisecond)

	sub.Unsubscribe()
	sub.Unsubscribe()

	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatal("bridge goroutine still running after Unsubscribe")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
