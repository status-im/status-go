package messaging

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeGateTimer struct {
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
	h.gate = newDeliveryGate(func(canDeliver bool) error {
		h.applied = append(h.applied, canDeliver)
		return nil
	}, func(_ time.Duration, fire func()) gateTimer {
		timer := &fakeGateTimer{fire: fire}
		h.timers = append(h.timers, timer)
		return timer
	})
	return h
}

func TestDeliveryGateFollowsOSConnectivity(t *testing.T) {
	h := newGateHarness()

	require.NoError(t, h.gate.setOSOffline(true))
	require.NoError(t, h.gate.setOSOffline(true))
	require.NoError(t, h.gate.setOSOffline(false))

	require.Equal(t, []bool{false, true}, h.applied)
}

// The node's own connectivity covers clients that never report the OS state,
// but it flaps, so only a disconnect that lasts the grace period holds messages.
func TestDeliveryGateHoldsAfterLastingNodeDisconnect(t *testing.T) {
	h := newGateHarness()

	require.NoError(t, h.gate.setNodeOnline(false))
	require.Empty(t, h.applied, "a fresh disconnect must not hold messages yet")
	require.Len(t, h.timers, 1)

	h.timers[0].fire()
	require.Equal(t, []bool{false}, h.applied)

	require.NoError(t, h.gate.setNodeOnline(true))
	require.Equal(t, []bool{false, true}, h.applied)
}

func TestDeliveryGateIgnoresShortNodeDisconnect(t *testing.T) {
	h := newGateHarness()

	require.NoError(t, h.gate.setNodeOnline(false))
	require.NoError(t, h.gate.setNodeOnline(true))
	require.True(t, h.timers[0].stopped)

	h.timers[0].fire() // a timer that fires despite Stop must have no effect
	require.Empty(t, h.applied)
}

func TestDeliveryGateNeedsBothSourcesToDeliver(t *testing.T) {
	h := newGateHarness()

	require.NoError(t, h.gate.setOSOffline(true))
	require.NoError(t, h.gate.setNodeOnline(false))
	h.timers[0].fire()
	require.NoError(t, h.gate.setOSOffline(false))
	require.Equal(t, []bool{false}, h.applied, "the node is still disconnected")

	require.NoError(t, h.gate.setNodeOnline(true))
	require.Equal(t, []bool{false, true}, h.applied)
}

// Rapid airplane-mode toggling: the network returns before the node's grace
// period ends, and a send without peers would only spend a retry.
func TestDeliveryGateWaitsForNodeAfterShortNetworkDrop(t *testing.T) {
	h := newGateHarness()

	require.NoError(t, h.gate.setOSOffline(true))
	require.NoError(t, h.gate.setNodeOnline(false))
	require.NoError(t, h.gate.setOSOffline(false))
	require.Equal(t, []bool{false}, h.applied, "the node has not reconnected yet")
	require.True(t, h.timers[0].stopped)

	require.NoError(t, h.gate.setNodeOnline(true))
	require.Equal(t, []bool{false, true}, h.applied)
}

// A client may report the same state again; without a network drop the node
// keeps its grace period.
func TestDeliveryGateKeepsGraceWhenOnlineIsReportedAgain(t *testing.T) {
	h := newGateHarness()

	require.NoError(t, h.gate.setNodeOnline(false))
	require.NoError(t, h.gate.setOSOffline(false))
	require.Empty(t, h.applied)
	require.False(t, h.timers[0].stopped)
}
