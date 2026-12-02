//go:build !linux

package waku

import (
	"sync"
	"time"

	"github.com/status-im/status-go/internal/panics"
)

func newRealTimeTicker(d time.Duration) (<-chan struct{}, func(), error) {
	t := time.NewTicker(d)
	ch := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer panics.LogOnPanic()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}
	}()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			t.Stop()
			close(done)
		})
	}, nil
}
