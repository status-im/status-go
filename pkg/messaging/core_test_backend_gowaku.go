package messaging

import (
	"go.uber.org/zap"

	"github.com/status-im/status-go/pkg/messaging/waku"
	"github.com/status-im/status-go/pkg/messaging/waku/types"
)

// goWakuTestBackend is a single node without peers that delivers to its own
// subscribers. It reports being connected, as the node would with peers:
// otherwise reliable messages are held.
type goWakuTestBackend struct {
	*waku.Waku
}

func newGoWakuTestBackend() (testBackend, error) {
	w, err := waku.New(nil, &waku.DefaultConfig, zap.NewNop(), &testTimeSource{})
	if err != nil {
		return nil, err
	}
	return &goWakuTestBackend{Waku: w}, nil
}

func (b *goWakuTestBackend) ConnectionState() types.ConnectionState {
	return types.ConnectionStateConnected
}

// SubscribeToConnStatusChanges returns a subscription without events, since the
// state never changes.
func (b *goWakuTestBackend) SubscribeToConnStatusChanges() (*types.ConnStatusSubscription, error) {
	return types.NewConnStatusSubscription(), nil
}
