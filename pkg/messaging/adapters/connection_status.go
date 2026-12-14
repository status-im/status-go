package adapters

import (
	"sync"

	"github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/messaging/utils"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
)

type ConnectionStatusSubscription struct {
	S        *wakutypes.ConnStatusSubscription
	c        <-chan types.ConnectionStatus
	done     chan struct{}
	doneOnce sync.Once
}

func NewConnectionStatusSubscription(s *wakutypes.ConnStatusSubscription) *ConnectionStatusSubscription {
	done := make(chan struct{})
	return &ConnectionStatusSubscription{
		S:    s,
		done: done,
		c: utils.BridgeChannels(s.C, done, func(status wakutypes.ConnStatus) types.ConnectionStatus {
			return types.ConnectionStatus{
				IsOnline: status.IsOnline,
				State:    status.State,
			}
		}),
	}
}

func (c *ConnectionStatusSubscription) C() <-chan types.ConnectionStatus {
	return c.c
}

func (c *ConnectionStatusSubscription) Unsubscribe() {
	c.doneOnce.Do(func() { close(c.done) })
	c.S.Unsubscribe()
}
