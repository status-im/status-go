package protocol

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/migrations"
	"github.com/status-im/status-go/internal/protocol/protobuf"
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

	require.NoError(t, messenger.persistence.SaveChat(Chat{ID: dm.ChatID, ChatType: ChatTypePrivateGroupChat, Active: true}))
	require.NoError(t, messenger.persistence.SaveChat(Chat{ID: channel.ChatID, ChatType: ChatTypeCommunityChat, Active: true}))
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
	require.NoError(t, messenger.persistence.SaveChat(Chat{ID: channel.ChatID, ChatType: ChatTypeCommunityChat, Active: true}))
	chats, err = messenger.CollapsedChatThreads()
	require.NoError(t, err)
	require.Empty(t, chats)
}

func TestCollapsedChatThreadsRenamePreservesExistingChats(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	persistence := newSQLitePersistence(db)

	require.NoError(t, persistence.SaveChat(Chat{ID: "channel", ChatType: ChatTypeCommunityChat, Active: true}))
	require.NoError(t, persistence.SaveChat(Chat{ID: "inactive", ChatType: ChatTypeCommunityChat}))
	_, err = db.Exec(`ALTER TABLE chats_with_collapsed_threads RENAME TO collapsed_chat_threads;
		INSERT INTO collapsed_chat_threads (chat_id) VALUES ('channel'), ('missing'), ('inactive')`)
	require.NoError(t, err)
	migration, err := migrations.Asset("1796990000_rename_chats_with_collapsed_threads.up.sql")
	require.NoError(t, err)
	_, err = db.Exec(string(migration))
	require.NoError(t, err)

	chats, err := persistence.CollapsedChatThreads()
	require.NoError(t, err)
	require.Equal(t, []CollapsedChatThreads{{ChatID: "channel"}}, chats)
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM chats_with_collapsed_threads").Scan(&count))
	require.Equal(t, 1, count)
}

func TestCollapsedChatThreadsClearWhenChatIsClosed(t *testing.T) {
	tests := map[string]func(*sqlitePersistence, *Chat) error{
		"deactivate": func(p *sqlitePersistence, chat *Chat) error {
			return p.DeactivateChat(chat, 0, false)
		},
		"save inactive": func(p *sqlitePersistence, chat *Chat) error {
			chat.Active = false
			return p.SaveChat(*chat)
		},
		"desktop block": func(p *sqlitePersistence, chat *Chat) error {
			_, err := p.BlockContact(&contacts.Contact{ID: chat.ID, Blocked: true}, true)
			return err
		},
	}
	for name, closeChat := range tests {
		t.Run(name, func(t *testing.T) {
			db, err := openTestDB()
			require.NoError(t, err)
			defer db.Close()
			p := newSQLitePersistence(db)
			chat := Chat{ID: "chat", ChatType: ChatTypePrivateGroupChat, Active: true}

			require.NoError(t, p.SaveChat(chat))
			require.NoError(t, p.SetChatThreadsCollapsed(chat.ID, true))
			require.NoError(t, closeChat(p, &chat))
			if !chat.Active {
				require.ErrorIs(t, p.SetChatThreadsCollapsed(chat.ID, true), ErrChatNotFound)
			}
			chat.Active = true
			require.NoError(t, p.SaveChat(chat))
			collapsed, err := p.CollapsedChatThreads()
			require.NoError(t, err)
			require.Empty(t, collapsed)
		})
	}
}

func TestCollapsedChatThreadsMobileBlockDeletesChatData(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	p := newSQLitePersistence(db)
	chat := Chat{ID: "contact", ChatType: ChatTypePrivateGroupChat, Active: true}
	require.NoError(t, p.SaveChat(chat))
	require.NoError(t, p.SetChatThreadsCollapsed(chat.ID, true))
	require.NoError(t, p.SaveMessages([]*common.Message{{
		ID: "own-message", LocalChatID: chat.ID, From: "self",
		ChatMessage: &protobuf.ChatMessage{Text: "hello"},
	}}))
	_, err = db.Exec(`INSERT INTO pending_thread_metadata (chat_id, thread_id, signer_pubkey, name, clock, received_at)
		VALUES (?, 'thread', X'01', 'thread', 1, 1)`, chat.ID)
	require.NoError(t, err)

	_, err = p.BlockContact(&contacts.Contact{ID: chat.ID, Blocked: true}, false)
	require.NoError(t, err)
	for _, query := range []string{
		"SELECT COUNT(*) FROM chats WHERE id = ?",
		"SELECT COUNT(*) FROM chats_with_collapsed_threads WHERE chat_id = ?",
		"SELECT COUNT(*) FROM pending_thread_metadata WHERE chat_id = ?",
		"SELECT COUNT(*) FROM user_messages WHERE local_chat_id = ?",
	} {
		var count int
		require.NoError(t, db.QueryRow(query, chat.ID).Scan(&count))
		require.Zero(t, count, query)
	}
}
