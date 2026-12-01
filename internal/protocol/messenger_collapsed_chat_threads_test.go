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
}
