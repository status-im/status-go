//go:build !linux

package waku

import (
	"errors"
	"time"
)

const realTimeTickerSupported = false

// Go's monotonic clock stops in sleep here too, so a plain ticker would add
// nothing over go-waku's own ping loop.
func newRealTimeTicker(time.Duration) (<-chan struct{}, func(), error) {
	return nil, nil, errors.New("real-time ticker needs CLOCK_BOOTTIME (linux)")
}
