package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConnStatusSubscriptionSendKeepsLatestWhenFull(t *testing.T) {
	sub := NewConnStatusSubscription()
	size := cap(sub.C)

	sent := make(chan bool, size+1)
	go func() {
		for i := 0; i < size; i++ {
			sent <- sub.Send(ConnStatus{State: ConnectionStateDisconnected})
		}
		sent <- sub.Send(ConnStatus{IsOnline: true, State: ConnectionStateConnected})
		sub.Unsubscribe()
		close(sent)
	}()
	for i := 0; i <= size; i++ {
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

	var last ConnStatus
	n := 0
	for s := range sub.C {
		last = s
		n++
	}
	require.Equal(t, size, n)
	require.Equal(t, ConnStatus{IsOnline: true, State: ConnectionStateConnected}, last)
	require.False(t, sub.Send(ConnStatus{}))
}
