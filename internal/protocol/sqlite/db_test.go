package sqlite

import (
	"testing"

	bindata "github.com/status-im/migrate/v4/source/go_bindata"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/db/appdatabase"
	dbsqlite "github.com/status-im/status-go/internal/db/sqlite"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/messaging"
)

func TestMigrateSDSStateFromDevelop(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, messaging.SQLiteMigrate(db, 0))
	// Develop has no SDS reliability migrations or persisted state.
	_, err = db.Exec(`
		DROP TABLE sds_received_messages;
		DROP TABLE sds_pending_retrieval_hints;
		DROP TABLE sds_retrieval_hints;
		DROP TABLE sds_channel_history;
		DROP TABLE sds_channel_metadata;
		DROP TABLE status_schema_migrations_reliability;
	`)
	require.NoError(t, err)

	names, getter, err := prepareMigrations(defaultMigrations)
	require.NoError(t, err)
	developVersion := uint(1796126700)
	require.NoError(t, dbsqlite.Migrate(db, bindata.Resource(names, bindata.AssetFunc(getter)), dbsqlite.MigrateOptions{
		MigrationTableName: migrationsTable,
		UntilVersion:       &developVersion,
	}))

	require.NoError(t, Migrate(db))
	_, err = db.Exec(`INSERT INTO processed_sds_messages (message_id, processed_at) VALUES ('after-upgrade', 1)`)
	require.NoError(t, err)
	var indexExists bool
	require.NoError(t, db.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_processed_sds_messages_processed_at'
	)`).Scan(&indexExists))
	require.True(t, indexExists)
	_, err = db.Exec(`INSERT INTO sds_channel_history (channel_id, message_id, lamport_timestamp, message)
		VALUES ('channel', 'message', 1, X'01')`)
	require.NoError(t, err)

	var seq int64
	require.NoError(t, db.QueryRow(`SELECT insertion_seq FROM sds_channel_history`).Scan(&seq))
	require.Positive(t, seq)
}
