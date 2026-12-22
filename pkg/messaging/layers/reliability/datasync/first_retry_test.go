package datasync

import (
	"testing"
	"time"

	mvdsnode "github.com/status-im/mvds/node"
	mvdsmigrations "github.com/status-im/mvds/persistenceutil"
	"github.com/status-im/mvds/state"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/testutils"
)

func TestBringFirstRetriesForward(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, mvdsmigrations.Migrate(db))
	store := mvdsnode.NewSQLitePersistence(db).StateStore()

	group := state.GroupID{1}
	peer := state.PeerID{2}
	entry := func(id byte, sendCount uint64, sendEpoch int64) state.State {
		return state.State{Type: state.MESSAGE, GroupID: &group, PeerID: peer, MessageID: state.MessageID{id}, SendCount: sendCount, SendEpoch: sendEpoch}
	}
	const epoch = 1000
	// With a 1s epoch the 5s ACK grace is 5 epochs.
	const firstAllowed = epoch + 5
	states := []state.State{
		entry(1, 1, epoch+240), // first retry pending: brought forward
		entry(2, 1, epoch+2),   // first retry already due within the grace: kept
		entry(3, 0, epoch+1),   // never sent: kept
		entry(4, 2, epoch+480), // later retry: kept
	}
	for _, s := range states {
		require.NoError(t, store.Add(s))
	}

	require.NoError(t, BringFirstRetriesForward(store, epoch, time.Second))

	got, err := store.All(epoch + 1000)
	require.NoError(t, err)
	epochs := map[byte]int64{}
	for _, s := range got {
		epochs[s.MessageID[0]] = s.SendEpoch
	}
	require.Equal(t, map[byte]int64{1: firstAllowed, 2: epoch + 2, 3: epoch + 1, 4: epoch + 480}, epochs)
}
