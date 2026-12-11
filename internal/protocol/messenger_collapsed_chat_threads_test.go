package protocol

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/protocol/sqlite"
)

func TestCollapsedChatThreadsPersistAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := appdatabase.InitializeDB(path, "password", 1)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, sqlite.Migrate(db))
	messenger := &Messenger{persistence: newSQLitePersistence(db)}

	require.ErrorIs(t, messenger.ToggleCollapsedChatThreads(&requests.ToggleCollapsedChatThreads{}),
		requests.ErrToggleCollapsedChatThreadsInvalidChatID)

	dm := &requests.ToggleCollapsedChatThreads{ChatID: "dm", Collapsed: true}
	channel := &requests.ToggleCollapsedChatThreads{ChatID: "channel", Collapsed: true}
	for _, collapsed := range []bool{true, false} {
		require.ErrorIs(t, messenger.ToggleCollapsedChatThreads(&requests.ToggleCollapsedChatThreads{
			ChatID: "missing", Collapsed: collapsed,
		}), ErrChatNotFound)
	}

	require.NoError(t, messenger.persistence.SaveChat(Chat{ID: dm.ChatID, ChatType: ChatTypePrivateGroupChat}))
	require.NoError(t, messenger.persistence.SaveChat(Chat{ID: channel.ChatID, ChatType: ChatTypeCommunityChat}))
	require.NoError(t, messenger.ToggleCollapsedChatThreads(dm))
	require.NoError(t, messenger.ToggleCollapsedChatThreads(channel))
	require.NoError(t, messenger.ToggleCollapsedChatThreads(channel))

	chats, err := messenger.CollapsedChatThreads()
	require.NoError(t, err)
	require.ElementsMatch(t, []CollapsedChatThreads{{ChatID: dm.ChatID}, {ChatID: channel.ChatID}}, chats)

	dm.Collapsed = false
	require.NoError(t, messenger.ToggleCollapsedChatThreads(dm))
	require.NoError(t, db.Close())

	reopened, err := appdatabase.InitializeDB(path, "password", 1)
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, sqlite.Migrate(reopened))
	messenger = &Messenger{persistence: newSQLitePersistence(reopened)}

	chats, err = messenger.CollapsedChatThreads()
	require.NoError(t, err)
	require.Equal(t, []CollapsedChatThreads{{ChatID: channel.ChatID}}, chats)

	require.NoError(t, messenger.persistence.DeleteChat(channel.ChatID))
	require.NoError(t, messenger.persistence.SaveChat(Chat{ID: channel.ChatID, ChatType: ChatTypeCommunityChat}))
	chats, err = messenger.CollapsedChatThreads()
	require.NoError(t, err)
	require.Empty(t, chats)
}

func TestCollapsedChatThreadsRenamePreservesExistingChats(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	persistence := newSQLitePersistence(db)

	require.NoError(t, persistence.SaveChat(Chat{ID: "channel", ChatType: ChatTypeCommunityChat}))
	_, err = db.Exec(`ALTER TABLE chats_with_collapsed_threads RENAME TO collapsed_chat_threads;
		INSERT INTO collapsed_chat_threads (chat_id) VALUES ('channel'), ('missing');
		UPDATE status_protocol_go_schema_migrations SET version = 1796213200`)
	require.NoError(t, err)
	require.NoError(t, sqlite.Migrate(db))

	chats, err := persistence.CollapsedChatThreads()
	require.NoError(t, err)
	require.Equal(t, []CollapsedChatThreads{{ChatID: "channel"}}, chats)
}
