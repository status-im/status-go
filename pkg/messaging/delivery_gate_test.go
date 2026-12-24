package messaging

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type fakeGateTimer struct {
	delay   time.Duration
	fire    func()
	stopped bool
}

func (t *fakeGateTimer) Stop() bool {
	t.stopped = true
	return true
}

type gateHarness struct {
	gate    *deliveryGate
	applied []bool
	timers  []*fakeGateTimer
}

func newGateHarness() *gateHarness {
	h := &gateHarness{}
	h.gate = newDeliveryGate(func(canDeliver bool) {
		h.applied = append(h.applied, canDeliver)
	}, func(delay time.Duration, fire func()) gateTimer {
		timer := &fakeGateTimer{delay: delay, fire: fire}
		h.timers = append(h.timers, timer)
		return timer
	}, zap.NewNop())
	return h
}

func TestDeliveryGateFollowsOSConnectivity(t *testing.T) {
	h := newGateHarness()

	h.gate.setOSOffline(true)
	h.gate.setOSOffline(true)
	h.gate.setOSOffline(false)

	require.Equal(t, []bool{false, true}, h.applied)
}

// The node's own connectivity covers clients that never report the OS state,
// but it flaps, so only a disconnect that lasts the grace period holds messages.
func TestDeliveryGateHoldsAfterLastingNodeDisconnect(t *testing.T) {
	h := newGateHarness()

	h.gate.setNodeOnline(false)
	require.Empty(t, h.applied, "a fresh disconnect must not hold messages yet")
	require.Len(t, h.timers, 1)

	h.timers[0].fire()
	require.Equal(t, []bool{false}, h.applied)

	h.gate.setNodeOnline(true)
	require.Equal(t, []bool{false, true}, h.applied)
}

// At startup the node has no peers yet, which is no churn to wait out: a
// message kept from the previous session would spend its first send on nobody.
func TestDeliveryGateHoldsFromStartUntilNodeConnects(t *testing.T) {
	h := newGateHarness()

	h.gate.start(false)
	require.Equal(t, []bool{false}, h.applied)

	h.gate.setNodeOnline(false)
	require.Empty(t, h.timers, "already held, no grace period to wait for")

	h.gate.setNodeOnline(true)
	require.Equal(t, []bool{false, true}, h.applied)
}

func TestDeliveryGateStartsOpenWhenNodeIsConnected(t *testing.T) {
	h := newGateHarness()

	h.gate.start(true)
	require.Empty(t, h.applied)
}

func TestDeliveryGateIgnoresShortNodeDisconnect(t *testing.T) {
	h := newGateHarness()

	h.gate.setNodeOnline(false)
	h.gate.setNodeOnline(true)
	require.True(t, h.timers[0].stopped)

	h.timers[0].fire() // a timer that fires despite Stop must have no effect
	require.Empty(t, h.applied)
}

func TestDeliveryGateNeedsBothSourcesToDeliver(t *testing.T) {
	h := newGateHarness()

	h.gate.setOSOffline(true)
	h.gate.setNodeOnline(false)
	h.timers[0].fire()
	h.gate.setOSOffline(false)
	require.Equal(t, []bool{false}, h.applied, "the node is still disconnected")

	h.gate.setNodeOnline(true)
	require.Equal(t, []bool{false, true}, h.applied)
}

// Rapid airplane-mode toggling: the network returns before the node's grace
// period ends, and a send without peers would only spend a retry.
func TestDeliveryGateWaitsForNodeAfterShortNetworkDrop(t *testing.T) {
	h := newGateHarness()

	h.gate.setOSOffline(true)
	h.gate.setNodeOnline(false)
	h.gate.setOSOffline(false)
	require.Equal(t, []bool{false}, h.applied, "the node has not reconnected yet")
	require.True(t, h.timers[0].stopped)

	h.gate.setNodeOnline(true)
	require.Equal(t, []bool{false, true}, h.applied)
}

// A client may report the same state again; without a network drop the node
// keeps its grace period.
func TestDeliveryGateKeepsGraceWhenOnlineIsReportedAgain(t *testing.T) {
	h := newGateHarness()

	h.gate.setNodeOnline(false)
	h.gate.setOSOffline(false)
	require.Empty(t, h.applied)
	require.False(t, h.timers[0].stopped)
}

// Some systems report no network while there is one, e.g. NetworkManager when
// it doesn't manage the active interface. A node that connects after that
// report proves it wrong.
func TestDeliveryGateNodeConnectingOverrulesOSOffline(t *testing.T) {
	h := newGateHarness()

	h.gate.setOSOffline(true)
	h.gate.setNodeOnline(false)
	h.gate.setNodeOnline(true)
	require.Equal(t, []bool{false, true}, h.applied)

	h.gate.setOSOffline(true)
	require.Equal(t, []bool{false, true}, h.applied, "a repeated report is no new drop")

	h.gate.setNodeOnline(false)
	require.Equal(t, []bool{false, true, false}, h.applied, "without the node the OS report stands again")
}

func TestDeliveryGateNewDropEndsOverrule(t *testing.T) {
	h := newGateHarness()

	h.gate.setOSOffline(true)
	h.gate.setNodeOnline(true)
	h.gate.setOSOffline(false)
	require.Equal(t, []bool{false, true}, h.applied)

	h.gate.setOSOffline(true)
	require.Equal(t, []bool{false, true, false}, h.applied)
}

// Right after a real drop the node still lists its peers and may report online
// again, e.g. going from connected to partially connected.
func TestDeliveryGateStaleNodeOnlineDoesNotOverruleOSOffline(t *testing.T) {
	h := newGateHarness()

	h.gate.setNodeOnline(true)
	h.gate.setOSOffline(true)
	h.gate.setNodeOnline(true)

	require.Equal(t, []bool{false}, h.applied)
}

// The OS can wrongly report no network while the node keeps its peers. A node
// that is still connected after osOfflineGrace proves it wrong.
func TestDeliveryGateNodeStayingConnectedOverrulesOSOffline(t *testing.T) {
	for name, report := range map[string]func(g *deliveryGate){
		"while running": func(g *deliveryGate) { g.setNodeOnline(true); g.setOSOffline(true) },
		"at startup":    func(g *deliveryGate) { g.setOSOffline(true); g.start(true) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newGateHarness()

			report(h.gate)
			require.Equal(t, []bool{false}, h.applied, "after a real drop the node still lists dead peers")
			require.Len(t, h.timers, 1)
			require.Equal(t, osOfflineGrace, h.timers[0].delay)

			h.gate.setOSOffline(true)
			h.gate.setNodeOnline(true)
			require.Len(t, h.timers, 1, "a repeated report doesn't restart the wait")

			h.timers[0].fire()
			require.Equal(t, []bool{false, true}, h.applied)
		})
	}
}

func TestDeliveryGateRealDropIsNotOverruled(t *testing.T) {
	for name, end := range map[string]func(g *deliveryGate){
		"the node loses its peers": func(g *deliveryGate) { g.setNodeOnline(false) },
		"the network returns":      func(g *deliveryGate) { g.setOSOffline(false); g.setOSOffline(true) },
		"the gate stops":           func(g *deliveryGate) { g.stop() },
	} {
		t.Run(name, func(t *testing.T) {
			h := newGateHarness()

			h.gate.setNodeOnline(true)
			h.gate.setOSOffline(true)
			end(h.gate)
			require.True(t, h.timers[0].stopped)

			applied := len(h.applied)
			h.timers[0].fire() // a timer that fires despite Stop must have no effect
			require.Len(t, h.applied, applied)
		})
	}
}
