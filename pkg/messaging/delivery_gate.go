package messaging

import (
	"sync"
	"time"
)

// nodeDisconnectGrace is how long the node must stay disconnected before
// messages are held: its connectivity flaps with peer churn.
const nodeDisconnectGrace = 10 * time.Second

type gateTimer interface {
	Stop() bool
}

type gateAfterFunc func(time.Duration, func()) gateTimer

// deliveryGate decides whether reliable (MVDS) messages can go out, which is
// narrower than "online": messages are held while the OS reports no network or
// the node has had no peers for nodeDisconnectGrace, since every send then
// fails and would only spend a retry.
type deliveryGate struct {
	mu         sync.Mutex
	apply      func(canDeliver bool) error
	afterFunc  gateAfterFunc
	osOffline  bool
	nodeDown   bool
	nodeTimer  gateTimer
	canDeliver bool
}

func newDeliveryGate(apply func(canDeliver bool) error, afterFunc gateAfterFunc) *deliveryGate {
	return &deliveryGate{apply: apply, afterFunc: afterFunc, canDeliver: true}
}

func (g *deliveryGate) setOSOffline(offline bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.osOffline && !offline && g.nodeTimer != nil {
		// The node lost its peers with the network: this is no churn to wait out.
		g.cancelNodeTimerLocked()
		g.nodeDown = true
	}
	g.osOffline = offline
	return g.updateLocked()
}

func (g *deliveryGate) setNodeOnline(online bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if online {
		g.cancelNodeTimerLocked()
		g.nodeDown = false
		return g.updateLocked()
	}
	if g.nodeDown || g.nodeTimer != nil {
		return nil
	}
	var timer gateTimer
	timer = g.afterFunc(nodeDisconnectGrace, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.nodeTimer != timer {
			return
		}
		g.nodeTimer = nil
		g.nodeDown = true
		_ = g.updateLocked()
	})
	g.nodeTimer = timer
	return nil
}

func (g *deliveryGate) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancelNodeTimerLocked()
}

func (g *deliveryGate) cancelNodeTimerLocked() {
	if g.nodeTimer != nil {
		g.nodeTimer.Stop()
		g.nodeTimer = nil
	}
}

func (g *deliveryGate) updateLocked() error {
	canDeliver := !g.osOffline && !g.nodeDown
	if canDeliver == g.canDeliver {
		return nil
	}
	g.canDeliver = canDeliver
	return g.apply(canDeliver)
}
