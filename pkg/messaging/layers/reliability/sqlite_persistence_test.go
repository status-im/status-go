package reliability

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/waku-org/sds-go-bindings/sds"

	"github.com/status-im/status-go/internal/testutils"
	reliabilitymigrations "github.com/status-im/status-go/pkg/messaging/layers/reliability/migrations"
)

const (
	sdsStateMigration        = "1793010000_add_sds_channel_state.up.sql"
	sdsHistoryOrderMigration = "1793010001_preserve_sds_history_insertion_order.up.sql"
)

func newSDSStateTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	applySDSMigration(t, db, sdsStateMigration)
	applySDSMigration(t, db, sdsHistoryOrderMigration)
	return db
}

func applySDSMigration(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	migration, err := reliabilitymigrations.Asset(name)
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
}

func TestSQLiteSDSPersistenceStoresLoadsAndDropsChannelState(t *testing.T) {
	db := newSDSStateTestDB(t)
	persistence := NewSQLitePersistence(db)

	meta := []byte("channel snapshot")
	require.NoError(t, persistence.SaveChannelMeta("channel-a", meta))
	require.NoError(t, persistence.UpdateHistory("channel-a", sds.HistoryUpdate{
		Append: []sds.HistoryMessage{
			{MessageID: "message-b", LamportTimestamp: 2, Data: []byte("b")},
			{MessageID: "message-a", LamportTimestamp: 1, Data: []byte("a")},
		},
	}))

	data, err := persistence.LoadChannel("channel-a")
	require.NoError(t, err)
	require.Equal(t, meta, data.Meta)
	require.Equal(t, [][]byte{[]byte("b"), []byte("a")}, data.MessageHistory)

	require.NoError(t, persistence.UpdateHistory("channel-a", sds.HistoryUpdate{
		Append: []sds.HistoryMessage{
			{MessageID: "message-b", LamportTimestamp: 3, Data: []byte("updated b")},
		},
	}))
	data, err = NewSQLitePersistence(db).LoadChannel("channel-a")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("updated b"), []byte("a")}, data.MessageHistory)

	require.NoError(t, persistence.UpdateHistory("channel-a", sds.HistoryUpdate{
		Evict: []string{"message-a"},
	}))
	data, err = persistence.LoadChannel("channel-a")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("updated b")}, data.MessageHistory)

	require.NoError(t, persistence.DropChannel("channel-a"))
	data, err = persistence.LoadChannel("channel-a")
	require.NoError(t, err)
	require.Empty(t, data.Meta)
	require.Empty(t, data.MessageHistory)
}

func TestSQLiteSDSHistoryOrderMigrationPreservesExistingEntries(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer(nil))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	applySDSMigration(t, db, sdsStateMigration)
	_, err = db.Exec(`INSERT INTO sds_channel_history (channel_id, message_id, lamport_timestamp, message)
		VALUES ('channel', 'newer', 5, X'05'), ('channel', 'recovered', 1, X'01')`)
	require.NoError(t, err)

	applySDSMigration(t, db, sdsHistoryOrderMigration)
	data, err := NewSQLitePersistence(db).LoadChannel("channel")
	require.NoError(t, err)
	require.Equal(t, [][]byte{{5}, {1}}, data.MessageHistory)
}
