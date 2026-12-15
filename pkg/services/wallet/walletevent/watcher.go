package walletevent

import (
	"context"

	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/event"

	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/pkg/services/wallet/async"
)

type EventCb func(event Event)

// Watcher executes a given callback whenever a wallet event gets sent
type Watcher struct {
	feed     *event.Feed
	group    *async.Group
	callback EventCb
}

func NewWatcher(feed *event.Feed, callback EventCb) *Watcher {
	return &Watcher{
		feed:     feed,
		callback: callback,
	}
}

func (w *Watcher) Start() {
	if w.group != nil {
		return
	}

	if w.feed == nil {
		logutils.ZapLogger().Error("nil feed")
		return
	}

	ch := make(chan Event, 10)
	sub := w.feed.Subscribe(ch)
	w.group = async.NewGroup(context.Background())
	w.group.Add(func(ctx context.Context) error {
		return watch(ctx, ch, sub, w.callback)
	})
}

func (w *Watcher) Stop() {
	if w.group != nil {
		w.group.Stop()
		w.group.Wait()
		w.group = nil
	}
}

func watch(ctx context.Context, ch chan Event, sub event.Subscription, callback EventCb) error {
	defer sub.Unsubscribe()

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-sub.Err():
			if err != nil {
				logutils.ZapLogger().Error("wallet event watcher subscription failed", zap.Error(err))
			}
		case ev := <-ch:
			if callback != nil {
				callback(ev)
			}
		}
	}
}
