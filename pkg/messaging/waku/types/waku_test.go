package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/panics"
)

func TestConnStatusSubscriptionSendKeepsLatestWhenFull(t *testing.T) {
	sub := NewConnStatusSubscription()
	size := cap(sub.C)

	statuses := make([]ConnStatus, size+1)
	for i := range statuses {
		state := ConnectionState(i % 3)
		statuses[i] = ConnStatus{IsOnline: state.IsOnline(), State: state}
	}

	sent := make(chan bool, len(statuses))
	go func() {
		defer panics.LogOnPanic()
		for _, s := range statuses {
			sent <- sub.Send(s)
		}
		sub.Unsubscribe()
		close(sent)
	}()
	for range statuses {
		select {
		case ok := <-sent:
			require.True(t, ok)
		case <-time.After(time.Second):
			t.Fatal("Send blocked on a full subscriber")
		}
	}
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("Unsubscribe blocked on a full subscriber")
	}

	var received []ConnStatus
	for s := range sub.C {
		received = append(received, s)
	}
	require.Equal(t, statuses[1:], received)
	require.False(t, sub.Send(ConnStatus{}))
}
