package utils

import "github.com/status-im/status-go/internal/panics"

// BridgeChannels returns a channel carrying every value from in, converted.
// It is closed once in is closed or done is closed, whichever comes first;
// closing done also releases a send nobody reads anymore.
func BridgeChannels[In any, Out any](in <-chan In, done <-chan struct{}, convert func(In) Out) <-chan Out {
	out := make(chan Out)
	go func() {
		defer panics.LogOnPanic()
		defer close(out)
		for {
			select {
			case <-done:
				return
			case v, ok := <-in:
				if !ok {
					return
				}
				select {
				case out <- convert(v):
				case <-done:
					return
				}
			}
		}
	}()
	return out
}

func BridgeChannelsSlice[In any, Out any](in <-chan []In, convert func(In) Out) <-chan []Out {
	out := make(chan []Out)
	go func() {
		defer panics.LogOnPanic()
		defer close(out)
		for v := range in {
			var converted []Out
			for _, item := range v {
				converted = append(converted, convert(item))
			}
			out <- converted
		}
	}()
	return out
}
