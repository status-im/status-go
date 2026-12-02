//go:build linux

package waku

import (
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/status-im/status-go/internal/panics"
)

const realTimeTickerSupported = true

// newRealTimeTicker ticks every d of CLOCK_BOOTTIME, which keeps counting
// while the device is suspended. It does not wake the device: a tick that falls
// due during suspend is delivered on the next wake.
func newRealTimeTicker(d time.Duration) (<-chan struct{}, func(), error) {
	fd, err := unix.TimerfdCreate(unix.CLOCK_BOOTTIME, unix.TFD_CLOEXEC|unix.TFD_NONBLOCK)
	if err != nil {
		return nil, nil, err
	}
	spec := unix.NsecToTimespec(d.Nanoseconds())
	if err := unix.TimerfdSettime(fd, 0, &unix.ItimerSpec{Interval: spec, Value: spec}, nil); err != nil {
		_ = unix.Close(fd)
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fd), "realtime-ticker")
	ch := make(chan struct{}, 1)
	go func() {
		defer panics.LogOnPanic()
		buf := make([]byte, 8)
		for {
			if _, err := f.Read(buf); err != nil {
				return
			}
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}()
	var once sync.Once
	return ch, func() { once.Do(func() { _ = f.Close() }) }, nil
}
