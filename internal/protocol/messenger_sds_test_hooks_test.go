package protocol

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/pkg/messaging/sdstest"
)

func TestEnqueueHistoricSyncSkippedWhenDisabled(t *testing.T) {
	t.Setenv("STATUS_DISABLE_AUTO_HISTORIC_MESSAGES", "1")
	t.Setenv("STATUS_SDS_TEST_HOOKS", "1")
	sdstest.Reset()
	t.Cleanup(sdstest.Reset)

	m := newHistoricSyncMessenger()
	m.enqueueHistoricSync(historicSyncRequest{To: time.Unix(200, 0)})

	m.historicSyncQueueMu.Lock()
	queued := len(m.historicSyncQueue)
	m.historicSyncQueueMu.Unlock()
	require.Zero(t, queued)
	require.Zero(t, sdstest.Snapshot().HistoricSyncEnqueues)
}

func TestEnqueueHistoricSyncCountedWhenHooksEnabled(t *testing.T) {
	t.Setenv("STATUS_SDS_TEST_HOOKS", "1")
	t.Setenv("STATUS_DISABLE_AUTO_HISTORIC_MESSAGES", "")
	sdstest.Reset()
	t.Cleanup(sdstest.Reset)

	m := newHistoricSyncMessenger()
	m.enqueueHistoricSync(historicSyncRequest{To: time.Unix(100, 0)})

	require.Equal(t, 1, sdstest.Snapshot().HistoricSyncEnqueues)
}

func newHistoricSyncMessenger() *Messenger {
	return &Messenger{
		logger:              zap.NewNop(),
		historicSyncTrigger: make(chan struct{}, 1),
	}
}

func TestTickCommunitySDSSyncRequiresHooks(t *testing.T) {
	t.Setenv("STATUS_SDS_TEST_HOOKS", "")
	_, err := (&Messenger{}).TickCommunitySDSSync(context.Background())
	require.ErrorIs(t, err, errSDSTestHooksDisabled)
}
