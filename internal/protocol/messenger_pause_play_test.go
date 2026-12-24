package protocol

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/communities/archive"
	"github.com/status-im/status-go/internal/protocol/pushnotificationclient"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/testutils"
)

func TestSetPausedUpdatesMessengerFlag(t *testing.T) {
	m := &Messenger{}

	m.SetPaused(true)
	require.True(t, m.isPaused())

	m.SetPaused(false)
	require.False(t, m.isPaused())
}

func TestSetPausedDoesNotEnqueueForegroundCatchup(t *testing.T) {
	m := &Messenger{
		started:             true,
		logger:              zap.NewNop(),
		historicSyncTrigger: make(chan struct{}, 1),
	}

	m.SetPaused(true)
	m.SetPaused(false)

	m.historicSyncQueueMu.Lock()
	require.Empty(t, m.historicSyncQueue)
	m.historicSyncQueueMu.Unlock()

	m.SetPaused(false)
	m.historicSyncQueueMu.Lock()
	require.Empty(t, m.historicSyncQueue, "idempotent resume must not enqueue a catch-up")
	m.historicSyncQueueMu.Unlock()
}

func TestAutomaticHistoricSyncIsDeferredWhilePaused(t *testing.T) {
	m := &Messenger{}
	m.SetPaused(true)

	executed, err := m.runAutomaticHistoricSync(historicSyncRequest{
		From: time.Unix(100, 0),
		To:   time.Unix(200, 0),
	})

	require.NoError(t, err)
	require.False(t, executed)
}

// The node can reconnect in the background. That must not restart the push
// notification loops that pausing stopped; resuming does.
func TestReconnectWhilePausedKeepsPushNotificationLoopsStopped(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, sqlite.Migrate(db))

	client := pushnotificationclient.New(pushnotificationclient.NewPersistence(db), &pushnotificationclient.Config{Logger: zap.NewNop()}, nil, nil, nil)
	t.Cleanup(func() { _ = client.Stop() })
	loopsRunning := func() bool {
		v := reflect.ValueOf(client).Elem()
		return !v.FieldByName("registrationLoopQuitChan").IsNil() || !v.FieldByName("resendingLoopQuitChan").IsNil()
	}
	m := &Messenger{
		logger:                 zap.NewNop(),
		pushNotificationClient: client,
		archiveManager:         &archive.ArchiveManagerNop{},
	}

	m.SetPaused(true)
	m.handleConnectionChange(false)
	m.handleConnectionChange(true)
	require.False(t, loopsRunning())

	m.SetPaused(false)
	require.True(t, loopsRunning())
}
