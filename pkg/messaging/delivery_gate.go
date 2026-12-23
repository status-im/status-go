package messaging

import (
	"sync"
	"time"

	"go.uber.org/zap"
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
// fails and would only spend a retry. A node that connects after the OS reported
// no network overrules that report, until the node disconnects or the OS reports
// a new drop. apply runs under the gate's lock and may wait for a send in
// progress.
type deliveryGate struct {
	logger      *zap.Logger
	mu          sync.Mutex
	apply       func(canDeliver bool)
	afterFunc   gateAfterFunc
	osOffline   bool
	osOverruled bool
	nodeOnline  bool // last report, without the grace period
	nodeDown    bool
	nodeTimer   gateTimer
	canDeliver  bool
}

func newDeliveryGate(apply func(canDeliver bool), afterFunc gateAfterFunc, logger *zap.Logger) *deliveryGate {
	return &deliveryGate{logger: logger, apply: apply, afterFunc: afterFunc, canDeliver: true}
}

// start holds messages from the beginning when the node has no peers yet, without
// the grace period: messages kept from the previous session would otherwise
// spend a send on nobody. Call it before the outbound loop starts.
func (g *deliveryGate) start(nodeOnline bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.nodeOnline = nodeOnline
	g.nodeDown = !nodeOnline
	g.updateLocked()
}

func (g *deliveryGate) setOSOffline(offline bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.osOffline && !offline && g.nodeTimer != nil {
		// The node lost its peers with the network: this is no churn to wait out.
		g.cancelNodeTimerLocked()
		g.nodeDown = true
	}
	if offline != g.osOffline {
		g.osOverruled = false
	}
	g.osOffline = offline
	g.updateLocked()
}

func (g *deliveryGate) setNodeOnline(online bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	connected := online && !g.nodeOnline
	g.nodeOnline = online
	if online {
		if connected && g.osOffline {
			g.osOverruled = true
			g.logger.Warn("the OS reports no network but the node connected, messages are sent")
		}
		g.cancelNodeTimerLocked()
		g.nodeDown = false
		g.updateLocked()
		return
	}
	g.osOverruled = false
	g.updateLocked()
	if g.nodeDown || g.nodeTimer != nil {
		return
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
		g.updateLocked()
	})
	g.nodeTimer = timer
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

func (g *deliveryGate) updateLocked() {
	canDeliver := (!g.osOffline || g.osOverruled) && !g.nodeDown
	if canDeliver == g.canDeliver {
		return
	}
	g.canDeliver = canDeliver
	g.apply(canDeliver)
}
