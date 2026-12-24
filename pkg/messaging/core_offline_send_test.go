package messaging

import (
	"context"
	"testing"
	"time"

	mvdsnode "github.com/status-im/mvds/node"
	mvdsmigrations "github.com/status-im/mvds/persistenceutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/connection"
	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/instrumentation/trace"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/messaging/common"
	"github.com/status-im/status-go/pkg/messaging/controller"
	"github.com/status-im/status-go/pkg/messaging/controller/sender"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability"
	"github.com/status-im/status-go/pkg/messaging/layers/transport"
	"github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/pubsub"
)

// status-im/status-go#8245: a reliable private message sent while the device is
// offline must be queued in MVDS, not published once and forgotten.
func TestOfflineReliableSendIsQueued(t *testing.T) {
	identity, err := crypto.GenerateKey()
	require.NoError(t, err)
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, mvdsmigrations.Migrate(db))

	r, err := reliability.NewReliability(mvdsnode.NewSQLitePersistence(db), identity, func(string, []reliability.MissingDependency, string) error { return nil }, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(r.Close)

	stack := &common.MessagingStack{Transport: &transport.Transport{}, Reliability: r}
	ctrl := controller.NewController(identity, stack, nil, nil, pubsub.NewPublisher(), zap.NewNop(), trace.NewNoopTracer())
	require.NoError(t, ctrl.StartReliability())
	core := &Core{config: config{logger: zap.NewNop()}, stack: stack, controller: ctrl}
	core.deliveryGate = newDeliveryGate(core.setReliabilityOnline, func(time.Duration, func()) gateTimer { return &fakeGateTimer{} }, zap.NewNop())

	core.connectionChanged(connection.State{Offline: true})

	scheduled, unsubscribe := pubsub.Subscribe[sender.ScheduledReliableSend](ctrl.Sender().Publisher(), 1)
	defer unsubscribe()

	recipient, err := crypto.GenerateKey()
	require.NoError(t, err)
	require.NoError(t, ctrl.Sender().SendPrivate(context.Background(), types.SendPrivateParams{
		Sender:          identity,
		Recipient:       &recipient.PublicKey,
		Payload:         []byte("hello"),
		WithReliability: true,
	}))

	select {
	case <-scheduled:
	case <-time.After(time.Second):
		t.Fatal("offline message was not queued for reliable delivery")
	}
}
