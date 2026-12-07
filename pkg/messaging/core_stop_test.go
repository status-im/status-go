package messaging

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/internal/timesource"
)

type stopCountingWaku struct {
	*testWakuWrapper
	stops int
}

func (w *stopCountingWaku) Stop() error {
	w.stops++
	return nil
}

func TestAFailedStopStepStillStopsWaku(t *testing.T) {
	env, err := NewTestMessagingEnvironment()
	require.NoError(t, err)
	require.NoError(t, env.Setup(t))
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, SQLiteMigrate(db, 0))
	identity, err := crypto.GenerateKey()
	require.NoError(t, err)

	waku := &stopCountingWaku{testWakuWrapper: env.waku}
	core, err := newCore(waku, CoreParams{Identity: identity, InstallationID: "1", TimeSource: timesource.DefaultService()}, newConfig(WithSQLitePersistence(db)))
	require.NoError(t, err)
	require.NoError(t, core.start())

	unregisterErr := errors.New("unregister failed")
	original := unregisterMetrics
	unregisterMetrics = func() error { return unregisterErr }
	t.Cleanup(func() { unregisterMetrics = original })
	core.metricsEnabled = true

	require.ErrorIs(t, core.stop(), unregisterErr)
	require.Equal(t, 1, waku.stops, "waku is stopped although an earlier step failed")
}
