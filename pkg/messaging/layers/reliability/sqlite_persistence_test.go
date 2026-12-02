package reliability

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/waku-org/sds-go-bindings/sds"

	"github.com/status-im/status-go/internal/db/sqlite"
	"github.com/status-im/status-go/internal/testutils"
	reliabilitymigrations "github.com/status-im/status-go/pkg/messaging/layers/reliability/migrations"
	"github.com/status-im/status-go/pkg/messaging/types"
)

const (
	sdsStateMigration          = "1793010000_add_sds_channel_state.up.sql"
	sdsHistoryOrderMigration   = "1793010001_preserve_sds_history_insertion_order.up.sql"
	sdsRetrievalHintsMigration = "1793650000_add_sds_retrieval_hints.up.sql"
	sdsOrphanHintsMigration    = "1793650001_remove_orphan_sds_retrieval_hints.up.sql"
	sdsPendingHintsMigration   = "1793650002_add_sds_pending_retrieval_hints.up.sql"
)

func newSDSStateTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	applySDSMigration(t, db, sdsStateMigration)
	applySDSMigration(t, db, sdsHistoryOrderMigration)
	applySDSMigration(t, db, sdsRetrievalHintsMigration)
	applySDSMigration(t, db, sdsPendingHintsMigration)
	applySDSMigration(t, db, "1794330000_add_sds_received_messages.up.sql")
	return db
}

func applySDSMigration(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	migration, err := reliabilitymigrations.Asset(name)
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)
}

func testSDSReceiptMessageID(id byte) string {
	return fmt.Sprintf("0x%064x", id)
}

func TestSQLiteReceivedSDSMessagesSurviveHistoryEviction(t *testing.T) {
	db := newSDSStateTestDB(t)
	store := NewSQLiteRetrievalHintPersistence(db)
	history := NewSQLitePersistence(db)
	receivedID := testSDSReceiptMessageID(1)
	outgoingID := testSDSReceiptMessageID(2)
	require.NoError(t, history.UpdateHistory("channel", sds.HistoryUpdate{
		Append: []sds.HistoryMessage{{MessageID: "outgoing", Data: []byte("outgoing")}},
	}))
	require.NoError(t, store.SaveSDSRetrievalHints("channel", "outgoing", [][]byte{[]byte("hash")}))
	received, err := store.IsSDSMessageReceived("channel", outgoingID)
	require.NoError(t, err)
	require.False(t, received, "outgoing retrieval hints do not prove receipt")
	require.NoError(t, store.SaveSDSMessageReceived("channel", receivedID, [][]byte{{1}}))
	require.NoError(t, store.SaveSDSMessageReceived("channel", receivedID, [][]byte{{1}}))
	require.NoError(t, history.UpdateHistory("channel", sds.HistoryUpdate{Evict: []string{receivedID}}))
	require.NoError(t, history.DropChannel("channel"))
	received, err = NewSQLiteRetrievalHintPersistence(db).IsSDSMessageReceived("channel", receivedID)
	require.NoError(t, err)
	require.True(t, received)
	received, err = store.IsSDSMessageReceived("other-channel", receivedID)
	require.NoError(t, err)
	require.False(t, received)
	require.Error(t, store.SaveSDSMessageReceived("", receivedID, [][]byte{{1}}))
	require.Error(t, store.SaveSDSMessageReceived("channel", "", [][]byte{{1}}))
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

func TestSQLiteReceivedSDSMessageTTL(t *testing.T) {
	db := newSDSStateTestDB(t)
	start := time.Unix(1_800_000_000, 0)
	now := start
	store := &SQLitePersistence{db: db, now: func() time.Time { return now }}
	require.Equal(t, 31*24*time.Hour, types.StoreMessageRetention)
	oldID := testSDSReceiptMessageID(1)
	recentID := testSDSReceiptMessageID(2)
	require.NoError(t, store.SaveSDSMessageReceived("channel", oldID, [][]byte{{1}}))

	now = start.Add(types.StoreMessageRetention - time.Second)
	require.NoError(t, store.SaveSDSMessageReceived("channel", oldID, [][]byte{{1}}))
	require.NoError(t, store.SaveSDSMessageReceived("channel", recentID, [][]byte{{1}}))
	received, err := store.IsSDSMessageReceived("channel", oldID)
	require.NoError(t, err)
	require.True(t, received)
	require.NoError(t, store.DeleteExpiredSDSReceivedMessages())

	// Reopening storage preserves the original receipt time, even after a duplicate.
	store = &SQLitePersistence{db: db, now: func() time.Time { return now }}
	now = start.Add(types.StoreMessageRetention)
	received, err = store.IsSDSMessageReceived("channel", oldID)
	require.NoError(t, err)
	require.False(t, received, "expiry must apply before periodic deletion")
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM sds_received_messages").Scan(&count))
	require.Equal(t, 2, count)
	require.NoError(t, store.DeleteExpiredSDSReceivedMessages())
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM sds_received_messages").Scan(&count))
	require.Equal(t, 1, count)
	received, err = store.IsSDSMessageReceived("channel", recentID)
	require.NoError(t, err)
	require.True(t, received)
	require.NoError(t, store.DeleteExpiredSDSReceivedMessages())

	now = now.Add(types.StoreMessageRetention)
	require.NoError(t, store.DeleteExpiredSDSReceivedMessages())
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM sds_received_messages").Scan(&count))
	require.Zero(t, count)
}

func TestSQLiteReceivedSDSMessageErrors(t *testing.T) {
	db := newSDSStateTestDB(t)
	store := NewSQLiteRetrievalHintPersistence(db)
	_, err := db.Exec("DROP TABLE sds_received_messages")
	require.NoError(t, err)
	messageID := testSDSReceiptMessageID(1)
	require.Error(t, store.SaveSDSMessageReceived("channel", messageID, [][]byte{{1}}))
	received, err := store.IsSDSMessageReceived("channel", messageID)
	require.Error(t, err)
	require.False(t, received)
	require.Error(t, store.DeleteExpiredSDSReceivedMessages())
}

func TestSQLiteReceivedSDSMessageAndHintsAreAtomic(t *testing.T) {
	db := newSDSStateTestDB(t)
	store := NewSQLitePersistence(db)
	const channel = "channel"
	id := testSDSReceiptMessageID(1)
	hashes := [][]byte{{1}, {2}}

	_, err := db.Exec(`
		CREATE TRIGGER fail_second_pending_hint BEFORE INSERT ON sds_pending_retrieval_hints
		WHEN NEW.envelope_hash = X'02'
		BEGIN SELECT RAISE(ABORT, 'injected hint write failure'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, store.SaveSDSMessageReceived(channel, id, hashes), "injected hint write failure")
	received, err := store.IsSDSMessageReceived(channel, id)
	require.NoError(t, err)
	require.False(t, received)
	var pendingCount int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sds_pending_retrieval_hints`).Scan(&pendingCount))
	require.Zero(t, pendingCount)

	_, err = db.Exec(`DROP TRIGGER fail_second_pending_hint`)
	require.NoError(t, err)
	require.NoError(t, store.SaveSDSMessageReceived(channel, id, hashes))
	received, err = store.IsSDSMessageReceived(channel, id)
	require.NoError(t, err)
	require.True(t, received)
	got, err := store.LoadSDSRetrievalHints(channel, id)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoError(t, store.UpdateHistory(channel, sds.HistoryUpdate{
		Append: []sds.HistoryMessage{{MessageID: id, Data: []byte("message")}},
	}))
	got, err = store.LoadSDSRetrievalHints(channel, id)
	require.NoError(t, err)
	require.Equal(t, hashes, got)
}

func TestSQLiteSDSRetrievalHintsFollowHistoryLifecycle(t *testing.T) {
	db := newSDSStateTestDB(t)
	history := NewSQLitePersistence(db)

	require.NoError(t, history.UpdateHistory("channel-a", sds.HistoryUpdate{
		Append: []sds.HistoryMessage{{MessageID: "message-a", Data: []byte("a")}},
	}))
	require.NoError(t, history.UpdateHistory("channel-b", sds.HistoryUpdate{
		Append: []sds.HistoryMessage{{MessageID: "message-a", Data: []byte("a")}},
	}))
	require.NoError(t, history.SaveSDSRetrievalHints("channel-a", "message-a", [][]byte{
		[]byte("hash-a"),
		[]byte("hash-shared"),
	}))
	require.NoError(t, history.SaveSDSRetrievalHints("channel-b", "message-a", [][]byte{
		[]byte("hash-b"),
		[]byte("hash-shared"),
	}))

	restartedStore := NewSQLiteRetrievalHintPersistence(db)
	got, err := restartedStore.LoadSDSRetrievalHints("channel-a", "message-a")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("hash-a"), []byte("hash-shared")}, got)
	got, err = restartedStore.LoadSDSRetrievalHints("channel-b", "message-a")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("hash-b"), []byte("hash-shared")}, got)

	require.NoError(t, history.UpdateHistory("channel-a", sds.HistoryUpdate{
		Evict: []string{"message-a"},
	}))
	require.NoError(t, history.SaveSDSRetrievalHints("channel-a", "message-a", [][]byte{[]byte("late-a")}))
	got, err = restartedStore.LoadSDSRetrievalHints("channel-a", "message-a")
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = restartedStore.LoadSDSRetrievalHints("channel-b", "message-a")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("hash-b"), []byte("hash-shared")}, got)

	require.NoError(t, history.DropChannel("channel-b"))
	require.NoError(t, history.SaveSDSRetrievalHints("channel-b", "message-a", [][]byte{[]byte("late-b")}))
	got, err = restartedStore.LoadSDSRetrievalHints("channel-b", "message-a")
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestSQLiteSDSPendingHintsSurviveRestartAndLargeCatchUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sds.db")
	db, err := sqlite.OpenDB(path, "password", 1)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	for _, name := range []string{sdsStateMigration, sdsHistoryOrderMigration, sdsRetrievalHintsMigration, sdsPendingHintsMigration} {
		applySDSMigration(t, db, name)
	}

	const channelID = "channel"
	const messageCount = 600
	store := NewSQLitePersistence(db)
	// Two hashes stand for a complete segmented message received first in catch-up.
	newestID := fmt.Sprint(messageCount)
	newestHashes := [][]byte{[]byte("segment-1"), []byte("segment-2")}
	require.NoError(t, store.SaveSDSRetrievalHints(channelID, newestID, newestHashes))
	for i := messageCount - 1; i >= 1; i-- {
		require.NoError(t, store.SaveSDSRetrievalHints(channelID, fmt.Sprint(i), [][]byte{[]byte("envelope")}))
	}
	require.NoError(t, store.SaveSDSRetrievalHints(channelID, newestID, [][]byte{[]byte("alternate envelope")}))
	got, err := store.LoadSDSRetrievalHints(channelID, newestID)
	require.NoError(t, err)
	require.Empty(t, got)
	require.NoError(t, db.Close())

	reopened, err := sqlite.OpenDB(path, "password", 1)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	restarted := NewSQLitePersistence(reopened)
	var appendHistory []sds.HistoryMessage
	for i := 1; i <= messageCount; i++ {
		appendHistory = append(appendHistory, sds.HistoryMessage{MessageID: fmt.Sprint(i), Data: []byte("message")})
	}
	require.NoError(t, restarted.UpdateHistory(channelID, sds.HistoryUpdate{Append: appendHistory}))

	got, err = restarted.LoadSDSRetrievalHints(channelID, newestID)
	require.NoError(t, err)
	require.Equal(t, newestHashes, got)
	var activeMessages, pendingRows int
	require.NoError(t, reopened.QueryRow(`SELECT COUNT(DISTINCT message_id) FROM sds_retrieval_hints`).Scan(&activeMessages))
	require.Equal(t, messageCount, activeMessages)
	require.NoError(t, reopened.QueryRow(`SELECT COUNT(*) FROM sds_pending_retrieval_hints`).Scan(&pendingRows))
	require.Zero(t, pendingRows)
}

func TestSQLiteSDSPendingHintsExpireAndAreClearedWithChannelState(t *testing.T) {
	db := newSDSStateTestDB(t)
	store := NewSQLitePersistence(db)
	hashes := [][]byte{[]byte("envelope")}
	require.NoError(t, store.SaveSDSRetrievalHints("channel", "expired", hashes))
	require.NoError(t, store.SaveSDSRetrievalHints("channel", "also-expired", hashes))
	_, err := db.Exec(`UPDATE sds_pending_retrieval_hints SET expires_at = 0`)
	require.NoError(t, err)
	require.NoError(t, store.UpdateHistory("channel", sds.HistoryUpdate{
		Append: []sds.HistoryMessage{{MessageID: "expired", Data: []byte("message")}},
	}))
	got, err := store.LoadSDSRetrievalHints("channel", "expired")
	require.NoError(t, err)
	require.Empty(t, got)

	require.NoError(t, store.SaveSDSRetrievalHints("channel", "to-evict", hashes))
	require.NoError(t, store.SaveSDSRetrievalHints("channel", "to-drop", hashes))
	require.NoError(t, store.SaveSDSRetrievalHints("other-channel", "to-keep", hashes))
	require.NoError(t, store.UpdateHistory("channel", sds.HistoryUpdate{Evict: []string{"to-evict"}}))

	var pendingRows int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sds_pending_retrieval_hints WHERE channel_id = 'channel'`).Scan(&pendingRows))
	require.Equal(t, 1, pendingRows)
	require.NoError(t, store.DropChannel("channel"))
	var remainingChannel string
	require.NoError(t, db.QueryRow(`SELECT channel_id FROM sds_pending_retrieval_hints`).Scan(&remainingChannel))
	require.Equal(t, "other-channel", remainingChannel)
}

func TestSQLiteMigrationRemovesOrphanSDSRetrievalHints(t *testing.T) {
	db := newSDSStateTestDB(t)
	_, err := db.Exec(`
		INSERT INTO sds_channel_history (channel_id, message_id, lamport_timestamp, message)
		VALUES ('retained-channel', 'shared-id', 0, X'01');
		INSERT INTO sds_retrieval_hints VALUES
			('retained-channel', 'shared-id', X'01'),
			('other-channel', 'shared-id', X'02'),
			('retained-channel', 'absent-id', X'03')`)
	require.NoError(t, err)

	migration, err := reliabilitymigrations.Asset(sdsOrphanHintsMigration)
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)

	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sds_retrieval_hints`).Scan(&count))
	require.Equal(t, 1, count)
	got, err := NewSQLitePersistence(db).LoadSDSRetrievalHints("retained-channel", "shared-id")
	require.NoError(t, err)
	require.Equal(t, [][]byte{{1}}, got)
}
