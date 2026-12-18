package protocol

import (
	"bytes"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/testutils"
)

func TestTableUserMessagesAllFieldsCount(t *testing.T) {
	db := sqlitePersistence{}
	expected := len(strings.Split(db.tableUserMessagesAllFields(), ","))
	require.Equal(t, expected, db.tableUserMessagesAllFieldsCount())
}

func TestBackedUpMessagesPreserveThreadID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	p := newSQLitePersistence(db)

	require.NoError(t, insertMinimalMessage(p, "parent"))
	require.NoError(t, insertMinimalThreadMessage(p, "reply", "thread"))
	_, err = db.Exec(`UPDATE user_messages SET thread_id = NULL WHERE id = 'parent'`)
	require.NoError(t, err)

	messages, err := p.AllMessagesForBackup()
	require.NoError(t, err)
	require.Len(t, messages, 2)
	require.Empty(t, messages[0].ThreadId)
	require.Equal(t, "thread", messages[1].ThreadId)

	restoredDB, err := openTestDB()
	require.NoError(t, err)
	defer restoredDB.Close()
	restored := newSQLitePersistence(restoredDB)
	require.NoError(t, restored.SaveBackedUpMessages(messages))
	parent, err := restored.MessageByID("parent")
	require.NoError(t, err)
	require.Empty(t, parent.GetThreadId())
	reply, err := restored.MessageByID("reply")
	require.NoError(t, err)
	require.Equal(t, "thread", reply.GetThreadId())
}

func TestSaveMissingBackedUpMessagesPreservesExistingMessages(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	p := newSQLitePersistence(db)

	chat := CreatePublicChat(testPublicChatID, &testTimeSource{})
	require.NoError(t, p.ClearHistory(chat, 2))
	require.NoError(t, insertMinimalDeletedMessage(p, "existing"))

	backupMessage := func(id string, clock uint64) *protobuf.BackedUpMessage {
		return &protobuf.BackedUpMessage{
			Id: id, ChatId: testPublicChatID, Text: "backed-up-text", Clock: clock, Timestamp: clock,
			ContentType: int64(protobuf.ChatMessage_TEXT_PLAIN), MessageType: protobuf.MessageType_COMMUNITY_CHAT,
			PinnedBy:       "sender",
			EmojiReactions: []*protobuf.BackedUpEmojiReaction{{Clock: clock, From: "sender", Emoji: "👍"}},
		}
	}
	batch := []*protobuf.BackedUpMessage{
		backupMessage("cleared", 1),
		backupMessage("at-cutoff", 2),
		backupMessage("existing", 3),
		backupMessage("missing", 4),
	}
	require.NoError(t, p.SaveMissingBackedUpMessages(batch))
	require.NoError(t, p.SaveMissingBackedUpMessages(batch))

	restored, err := p.MessagesExist([]string{"cleared", "at-cutoff"})
	require.NoError(t, err)
	require.False(t, restored["cleared"])
	require.False(t, restored["at-cutoff"])
	for _, table := range []string{"pin_messages", "emoji_reactions"} {
		var count int
		require.NoError(t, db.QueryRow("SELECT count(*) FROM "+table+" WHERE message_id <> 'missing'").Scan(&count))
		require.Zero(t, count)
		require.NoError(t, db.QueryRow("SELECT count(*) FROM "+table+" WHERE message_id = 'missing'").Scan(&count))
		require.Equal(t, 1, count)
	}

	existing, err := p.MessageByID("existing")
	require.NoError(t, err)
	require.Equal(t, "some-text", existing.Text, "Expected the local copy to be kept because it already existed")
	require.True(t, existing.Deleted, "Expected the local state of an existing message not to be reset by the backup")

	missing, err := p.MessageByID("missing")
	require.NoError(t, err)
	require.Equal(t, "backed-up-text", missing.Text)
}

func TestBackedUpMessagesRestoreTextDerivedFields(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	p := newSQLitePersistence(db)

	mention := "0x04" + strings.Repeat("ab", 64)
	text := "שלום @" + mention + " https://static.klipy.com/a.gif\nsecond line"
	require.NoError(t, p.SaveBackedUpMessages([]*protobuf.BackedUpMessage{{
		Id:          "restored",
		ChatId:      testPublicChatID,
		Text:        text,
		ContentType: int64(protobuf.ChatMessage_TEXT_PLAIN),
		MessageType: protobuf.MessageType_COMMUNITY_CHAT,
		Clock:       1,
		Timestamp:   1,
	}}))

	restored, err := p.MessageByID("restored")
	require.NoError(t, err)
	require.Equal(t, []string{"https://static.klipy.com/a.gif"}, restored.Links)
	require.Equal(t, []string{mention}, restored.Mentions)
	require.Equal(t, 1, restored.LineCount)
	require.True(t, restored.RTL)
}

func TestBackedUpThreadsRoundTripAndMerge(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	p := newSQLitePersistence(db)

	threads := []*protobuf.BackedUpThread{
		{ThreadId: "empty", ChatId: testPublicChatID, ParentMessageId: "absent-parent", Name: "Empty thread", LastActivityAt: 1000},
		{ThreadId: "placeholder", ChatId: testPublicChatID, ParentMessageId: "placeholder", ReadMessagesAtClockValue: 42, LastActivityAt: 2000},
	}
	require.NoError(t, p.SaveBackedUpThreads(threads))
	exported, err := p.AllThreadsForBackup()
	require.NoError(t, err)
	require.Equal(t, threads, exported)

	restoredDB, err := openTestDB()
	require.NoError(t, err)
	defer restoredDB.Close()
	restored := newSQLitePersistence(restoredDB)
	require.NoError(t, restored.SaveBackedUpThreads(exported))
	require.NoError(t, restored.SaveBackedUpThreads(exported))
	actual, err := restored.AllThreadsForBackup()
	require.NoError(t, err)
	require.Equal(t, exported, actual)

	require.NoError(t, restored.SaveBackedUpThreads([]*protobuf.BackedUpThread{
		{ThreadId: "empty", ChatId: testPublicChatID, ParentMessageId: "different-parent", Name: "Different name", ReadMessagesAtClockValue: 10},
		{ThreadId: "placeholder", ChatId: testPublicChatID, ParentMessageId: "different-parent", Name: "Filled name", ReadMessagesAtClockValue: 20},
	}))
	thread, err := restored.ThreadByID(testPublicChatID, "empty")
	require.NoError(t, err)
	require.Equal(t, "Empty thread", thread.Name)
	require.Equal(t, "absent-parent", thread.ParentMessageID)
	require.EqualValues(t, 10, thread.ReadMessagesAtClockValue)
	thread, err = restored.ThreadByID(testPublicChatID, "placeholder")
	require.NoError(t, err)
	require.Equal(t, "Filled name", thread.Name)
	require.Equal(t, "placeholder", thread.ParentMessageID)
	require.EqualValues(t, 42, thread.ReadMessagesAtClockValue)

	_, err = restoredDB.Exec(`UPDATE threads SET parent_message_id = '' WHERE thread_id = 'empty'`)
	require.NoError(t, err)
	require.NoError(t, restored.SaveBackedUpThreads([]*protobuf.BackedUpThread{{
		ThreadId: "empty", ChatId: testPublicChatID, ParentMessageId: "filled-parent", ReadMessagesAtClockValue: 99,
	}}))
	thread, err = restored.ThreadByID(testPublicChatID, "empty")
	require.NoError(t, err)
	require.Equal(t, "filled-parent", thread.ParentMessageID)
	require.EqualValues(t, 99, thread.ReadMessagesAtClockValue)
}

func TestThreadCreationReconcilesStoredReplies(t *testing.T) {
	const now = uint64(60 * 24 * time.Hour / time.Millisecond)
	for _, tc := range []struct {
		name      string
		at        uint64
		whisper   uint64
		deleted   bool
		hidden    bool
		otherChat bool
		want      uint64
	}{
		{name: "recent reply", at: now - 1000, want: now - 1000},
		{name: "future reply", at: now + 1000, want: now},
		{name: "whisper fallback", whisper: now - 1000, want: now - 1000},
		{name: "unknown time", want: 100},
		{name: "older reply", at: 50, want: 100},
		{name: "deleted reply", at: now, deleted: true, want: 100},
		{name: "deleted for me", at: now, hidden: true, want: 100},
		{name: "different chat", at: now, otherChat: true, want: 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := openTestDB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			p := newSQLitePersistence(db)
			p.threadClock = func() uint64 { return now }
			require.NoError(t, p.SaveChats([]*Chat{CreatePublicChat(testPublicChatID, &testTimeSource{})}))
			chatID := testPublicChatID
			if tc.otherChat {
				chatID = "other-chat"
			}
			require.NoError(t, p.SaveBackedUpMessages([]*protobuf.BackedUpMessage{{
				Id: "reply", ChatId: chatID, ThreadId: "parent", Timestamp: tc.at,
			}}))
			_, err = db.Exec(`UPDATE user_messages SET whisper_timestamp = ?, deleted = ?, deleted_for_me = ? WHERE id = 'reply'`,
				tc.whisper, tc.deleted, tc.hidden)
			require.NoError(t, err)
			require.NoError(t, p.UpsertThreadAt("parent", testPublicChatID, "parent", "", 100))
			thread, err := p.ThreadByID(testPublicChatID, "parent")
			require.NoError(t, err)
			require.Equal(t, tc.want, thread.LastActivityAt)

			_, err = db.Exec(`UPDATE user_messages SET timestamp = ?, deleted = FALSE, deleted_for_me = FALSE`, now)
			require.NoError(t, err)
			require.NoError(t, p.UpsertThreadAt("parent", testPublicChatID, "parent", "Name", now))
			thread, err = p.ThreadByID(testPublicChatID, "parent")
			require.NoError(t, err)
			require.Equal(t, tc.want, thread.LastActivityAt, "metadata must not reset existing activity")
		})
	}
}

func TestBackedUpThreadActivityRestore(t *testing.T) {
	const day = uint64(24 * time.Hour / time.Millisecond)
	const now = 60 * day
	for _, tc := range []struct {
		name        string
		local       uint64
		recorded    uint64
		message     uint64
		whisper     uint64
		want        uint64
		wantArchive bool
	}{
		{name: "new thread on old parent", recorded: now, message: now - 30*day, want: now},
		{name: "existing archived thread receives recorded activity", local: 1, recorded: now - day, want: now - day},
		{name: "recorded activity overrides newer messages", recorded: now - 10*day, message: now, want: now - 10*day, wantArchive: true},
		{name: "recorded activity never moves backwards", local: now, recorded: now - day, want: now},
		{name: "future recorded activity is bounded", recorded: now + day, want: now},
		{name: "legacy new thread uses old messages", message: now - 30*day, want: now - 30*day, wantArchive: true},
		{name: "legacy existing thread uses recent replies", local: 1, message: now - day, want: now - day},
		{name: "legacy activity never moves backwards", local: now, message: now - day, want: now},
		{name: "legacy new thread future messages are bounded", message: now + day, want: now},
		{name: "legacy future messages are bounded", local: 1, message: now + day, want: now},
		{name: "legacy whisper timestamp fallback", local: 1, whisper: now - day, want: now - day},
		{name: "legacy new thread future whisper timestamp is bounded", whisper: now + day, want: now},
		{name: "legacy existing thread future whisper timestamp is bounded", local: 1, whisper: now + day, want: now},
		{name: "legacy missing timestamps preserve local activity", local: 1, want: 1, wantArchive: true},
		{name: "legacy new thread without timestamps starts now", want: now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := openTestDB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			p := newSQLitePersistence(db)
			currentTime := now
			p.threadClock = func() uint64 { return currentTime }
			require.NoError(t, p.SaveChats([]*Chat{CreatePublicChat(testPublicChatID, &testTimeSource{})}))
			if tc.local > 0 {
				require.NoError(t, p.UpsertThreadAt("parent", testPublicChatID, "parent", "", tc.local))
			}
			require.NoError(t, p.SaveBackedUpMessages([]*protobuf.BackedUpMessage{
				{Id: "parent", ChatId: testPublicChatID, Timestamp: 1},
				{Id: "reply", ChatId: testPublicChatID, ThreadId: "parent", Timestamp: tc.message},
			}))
			if tc.whisper > 0 {
				_, err = db.Exec(`UPDATE user_messages SET whisper_timestamp = ? WHERE id = 'reply'`, tc.whisper)
				require.NoError(t, err)
			}
			// A zero-time parent lets the legacy no-timestamp cases exercise
			// the restore-time fallback rather than a message-derived time.
			if tc.message == 0 && tc.whisper == 0 {
				_, err = db.Exec(`UPDATE user_messages SET timestamp = 0, whisper_timestamp = 0`)
				require.NoError(t, err)
			}
			backup := []*protobuf.BackedUpThread{{
				ThreadId: "parent", ChatId: testPublicChatID, ParentMessageId: "parent", LastActivityAt: tc.recorded,
			}}
			for range 2 {
				require.NoError(t, p.SaveBackedUpThreads(backup))
				thread, err := p.ThreadByID(testPublicChatID, "parent")
				require.NoError(t, err)
				require.Equal(t, tc.want, thread.LastActivityAt)
				require.Equal(t, tc.wantArchive, thread.Archived)
			}
			currentTime = now + uint64(threadInactivityTTL.Milliseconds()) + 1
			thread, err := p.ThreadByID(testPublicChatID, "parent")
			require.NoError(t, err)
			require.Equal(t, tc.want, thread.LastActivityAt)
			require.True(t, thread.Archived, "restored timestamps must not extend activity beyond restore time plus the TTL")
		})
	}
}

func TestBackedUpThreadsRejectInvalidRecordsAndRollBack(t *testing.T) {
	for _, invalid := range []*protobuf.BackedUpThread{
		nil,
		{ChatId: testPublicChatID},
		{ThreadId: "missing-chat"},
		{ThreadId: "existing", ChatId: "different-chat"},
	} {
		db, err := openTestDB()
		require.NoError(t, err)
		p := newSQLitePersistence(db)
		require.NoError(t, p.UpsertThread("existing", testPublicChatID, "parent", "Existing"))
		require.Error(t, p.SaveBackedUpThreads([]*protobuf.BackedUpThread{
			{ThreadId: "new", ChatId: testPublicChatID, Name: "New"},
			invalid,
		}))
		_, err = p.ThreadByID(testPublicChatID, "new")
		require.ErrorIs(t, err, common.ErrRecordNotFound)
		thread, err := p.ThreadByID(testPublicChatID, "existing")
		require.NoError(t, err)
		require.Equal(t, "Existing", thread.Name)
		require.NoError(t, db.Close())
	}
}

func TestNormalizeThreadNameDoesNotSplitGraphemeClusters(t *testing.T) {
	const familyEmoji = "👨‍👩‍👧‍👦"
	input := strings.Repeat("a", 49) + familyEmoji + "x"

	name, _ := common.NormalizeThreadName(input, true)
	require.Equal(t, strings.Repeat("a", 49)+familyEmoji, name)
}

func TestSaveMessages(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	for i := 0; i < 10; i++ {
		id := strconv.Itoa(i)
		err := insertMinimalMessage(p, id)
		require.NoError(t, err)

		m, err := p.MessageByID(id)
		require.NoError(t, err)
		require.EqualValues(t, id, m.ID)
	}
}

// TestBridgeMessageDuplicateMessageID pins down a corruption reproduced against a
// live status-backend over JSON-RPC: sending two distinct bridge messages that
// happen to carry the same bridgeMessage.messageID silently destroys both of them.
//
// Observed on the wire:
//
//	a) send messageID "dup-fixed-id" / content "attempt 1"
//	   -> message 0x92d6c8c5..., bridgeMessage.content == "attempt 1"   (correct)
//	b) send messageID "dup-fixed-id" / content "attempt 2"
//	   -> a NEW message 0x70bdd257... is created, but its bridgeMessage
//	      comes back as {} (empty)
//	c) reading the chat back: 0x70bdd257... has contentType 18 and an empty
//	   bridgeMessage payload (unrenderable), while the ORIGINAL 0x92d6c8c5...
//	   has been rewritten to content "attempt 2".
//
// Mechanism (sqlitePersistence.SaveMessages): the user_messages row for the new
// message is inserted unconditionally, then bridgeMessageExists(messageID) sees the
// bridge_messages row belonging to the FIRST message, concludes "this is an edit",
// runs updateBridgeMessageContent(messageID, content) — which rewrites the first
// message's payload — and returns early, so saveBridgeMessage never inserts a
// bridge_messages row for the new user_messages id. The read path's
// "LEFT JOIN bridge_messages ON m1.id = bm.user_messages_id" then finds nothing and
// hands back a zero-valued BridgeMessage.
//
// The guard is keyed on the wrong column. bridge_messages has
// user_messages_id as its PRIMARY KEY (one payload per status message) while
// message_id is a plain column with DEFAULT "" — it is the bridge's own foreign id,
// used for reply threading, and is not an identity key. The guard was added in
// c92107976 "fix: handle bridge message edits" to support applyEditMessage, which
// re-saves the SAME common.Message.ID; distinguishing that case requires comparing
// user_messages_id, not message_id.
//
// Expected behaviour, asserted below: each distinct status message keeps its own
// bridge payload, and saving a second message never rewrites the first.
func TestBridgeMessageDuplicateMessageID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	const duplicateBridgeMessageID = "dup-fixed-id"

	saveBridge := func(statusMessageID, content string) error {
		return p.SaveMessages([]*common.Message{{
			ID:          statusMessageID,
			LocalChatID: testPublicChatID,
			From:        testPK,
			ChatMessage: &protobuf.ChatMessage{
				Text:        content,
				ContentType: protobuf.ChatMessage_BRIDGE_MESSAGE,
				ChatId:      testPublicChatID,
				Payload: &protobuf.ChatMessage_BridgeMessage{
					BridgeMessage: &protobuf.BridgeMessage{
						BridgeName: "discord",
						UserName:   "user1",
						UserID:     "123",
						Content:    content,
						MessageID:  duplicateBridgeMessageID,
					},
				},
			},
		}})
	}

	require.NoError(t, saveBridge("status-message-1", "attempt 1"))
	require.NoError(t, saveBridge("status-message-2", "attempt 2"))

	// (1) the second message must keep its own payload
	second, err := p.MessageByID("status-message-2")
	require.NoError(t, err)
	require.Equal(t, protobuf.ChatMessage_BRIDGE_MESSAGE, second.ContentType)
	secondPayload := second.GetBridgeMessage()
	require.NotNil(t, secondPayload, "second bridge message lost its payload entirely")
	assert.Equal(t, "attempt 2", secondPayload.Content,
		"second bridge message came back with an empty/incorrect payload; it is unrenderable in the client")
	assert.Equal(t, "discord", secondPayload.BridgeName)
	assert.Equal(t, duplicateBridgeMessageID, secondPayload.MessageID)

	// (2) the first message must not be silently rewritten by an unrelated save
	first, err := p.MessageByID("status-message-1")
	require.NoError(t, err)
	firstPayload := first.GetBridgeMessage()
	require.NotNil(t, firstPayload)
	assert.Equal(t, "attempt 1", firstPayload.Content,
		"saving a different status message silently mutated an already-delivered message")
}

// TestBridgeMessageEditSameStatusID is the counterpart of
// TestBridgeMessageDuplicateMessageID: applyEditMessage re-saves the same
// common.Message.ID, and that must still update the existing bridge payload
// rather than insert a second row (user_messages_id is the PRIMARY KEY).
func TestBridgeMessageEditSameStatusID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	saveBridge := func(content string) error {
		return p.SaveMessages([]*common.Message{{
			ID:          "status-message-1",
			LocalChatID: testPublicChatID,
			From:        testPK,
			ChatMessage: &protobuf.ChatMessage{
				Text:        content,
				ContentType: protobuf.ChatMessage_BRIDGE_MESSAGE,
				ChatId:      testPublicChatID,
				Payload: &protobuf.ChatMessage_BridgeMessage{
					BridgeMessage: &protobuf.BridgeMessage{
						BridgeName: "discord",
						UserName:   "user1",
						UserID:     "123",
						Content:    content,
						MessageID:  "bridge-id-1",
					},
				},
			},
		}})
	}

	require.NoError(t, saveBridge("original"))
	require.NoError(t, saveBridge("edited"))

	got, err := p.MessageByID("status-message-1")
	require.NoError(t, err)
	payload := got.GetBridgeMessage()
	require.NotNil(t, payload)
	assert.Equal(t, "edited", payload.Content)
	assert.Equal(t, "discord", payload.BridgeName)
	assert.Equal(t, "bridge-id-1", payload.MessageID)
}

func TestMessagesByIDs(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	var ids []string
	for i := 0; i < 10; i++ {
		id := strconv.Itoa(i)
		err := insertMinimalMessage(p, id)
		require.NoError(t, err)
		ids = append(ids, id)

	}
	m, err := p.MessagesByIDs(ids)
	require.NoError(t, err)
	require.Len(t, m, 10)
}

func TestMessagesByIDsAboveSQLiteParameterLimit(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	ids := make([]string, 40000)
	for i := range ids {
		ids[i] = "missing-" + strconv.Itoa(i)
	}
	stored := []int{0, 20000, len(ids) - 1}
	for _, i := range stored {
		ids[i] = "stored-" + strconv.Itoa(i)
		require.NoError(t, insertMinimalMessage(p, ids[i]))
	}

	m, err := p.MessagesByIDs(ids)
	require.NoError(t, err)
	require.Len(t, m, len(stored))
}

func TestMessagesByIDsReturnsARepeatedIDOnce(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	require.NoError(t, insertMinimalMessage(p, "repeated"))
	ids := make([]string, 1200)
	for i := range ids {
		ids[i] = "missing-" + strconv.Itoa(i)
	}
	ids[0] = "repeated"
	ids[len(ids)-1] = "repeated"

	m, err := p.MessagesByIDs(ids)
	require.NoError(t, err)
	require.Len(t, m, 1)
}

func TestMessagesByIDs_WithDiscordMessagesPayload(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	var ids []string
	for i := 0; i < 10; i++ {
		id := strconv.Itoa(i)
		err := insertMinimalMessage(p, id)
		require.NoError(t, err)
		err = insertMinimalDiscordMessage(p, id, id)
		require.NoError(t, err)
		ids = append(ids, id)
	}

	m, err := p.MessagesByIDs(ids)
	require.NoError(t, err)
	require.Len(t, m, 10)

	for _, _m := range m {
		require.NotNil(t, _m.GetDiscordMessage())
	}
}

func TestMessageByID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "1"

	err = insertMinimalMessage(p, id)
	require.NoError(t, err)

	m, err := p.MessageByID(id)
	require.NoError(t, err)
	require.EqualValues(t, id, m.ID)
}

func TestMessageByID_WithDiscordMessagePayload(t *testing.T) {

	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "1"
	discordMessageID := "2"

	err = insertMinimalDiscordMessage(p, id, discordMessageID)
	require.NoError(t, err)

	m, err := p.MessageByID(id)
	require.NoError(t, err)
	require.EqualValues(t, id, m.ID)
	require.NotNil(t, m.GetDiscordMessage())
	require.EqualValues(t, discordMessageID, m.GetDiscordMessage().Id)
	require.EqualValues(t, "2", m.GetDiscordMessage().Author.Id)
}

func TestMessageByID_WithDiscordMessageAttachmentPayload(t *testing.T) {

	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "1"
	discordMessageID := "2"

	err = insertDiscordMessageWithAttachments(p, id, discordMessageID)
	require.NoError(t, err)

	m, err := p.MessageByID(id)
	require.NoError(t, err)
	require.EqualValues(t, id, m.ID)

	dm := m.GetDiscordMessage()
	require.NotNil(t, dm)
	require.EqualValues(t, discordMessageID, dm.Id)

	require.NotNil(t, dm.Attachments)
	require.Len(t, dm.Attachments, 2)
}

func TestMessagesExist(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	err = insertMinimalMessage(p, "1")
	require.NoError(t, err)

	result, err := p.MessagesExist([]string{"1"})
	require.NoError(t, err)

	require.True(t, result["1"])

	err = insertMinimalMessage(p, "2")
	require.NoError(t, err)

	result, err = p.MessagesExist([]string{"1", "2", "3"})
	require.NoError(t, err)

	require.True(t, result["1"])
	require.True(t, result["2"])
	require.False(t, result["3"])
}

func TestMessageByChatID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	chatID := testPublicChatID
	count := 1000
	pageSize := 50

	var messages []*common.Message
	for i := 0; i < count; i++ {
		messages = append(messages, &common.Message{
			ID:          strconv.Itoa(i),
			LocalChatID: chatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: uint64(i),
			},
			From: testPK,
		})

		// Add some other chats.
		if count%5 == 0 {
			messages = append(messages, &common.Message{
				ID:          strconv.Itoa(count + i),
				LocalChatID: "other-chat",
				ChatMessage: &protobuf.ChatMessage{
					Clock: uint64(i),
				},

				From: testPK,
			})
		}
	}

	// Add some out-of-order message. Add more than page size.
	outOfOrderCount := pageSize + 1
	allCount := count + outOfOrderCount
	for i := 0; i < pageSize+1; i++ {
		messages = append(messages, &common.Message{
			ID:          strconv.Itoa(count*2 + i),
			LocalChatID: chatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: uint64(i),
			},

			From: testPK,
		})
	}

	err = p.SaveMessages(messages)
	require.NoError(t, err)

	var (
		result []*common.Message
		cursor string
		iter   int
	)
	for {
		var (
			items []*common.Message
			err   error
		)

		items, cursor, err = p.MessageByChatID(chatID, "", cursor, pageSize, false)
		require.NoError(t, err)
		result = append(result, items...)

		iter++
		if len(cursor) == 0 || iter > count {
			break
		}
	}
	require.Equal(t, "", cursor) // for loop should exit because of cursor being empty
	require.EqualValues(t, math.Ceil(float64(allCount)/float64(pageSize)), iter)
	require.Equal(t, len(result), allCount)
	require.True(
		t,
		// Verify descending order.
		sort.SliceIsSorted(result, func(i, j int) bool {
			return result[i].Clock > result[j].Clock
		}),
	)
}

func TestFirstUnseenMessageIDByChatID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	messageID, err := p.FirstUnseenMessageID(testPublicChatID)
	require.NoError(t, err)
	require.Equal(t, "", messageID)

	err = p.SaveMessages([]*common.Message{
		{
			ID:          "1",
			LocalChatID: testPublicChatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: 1,
				Text:  "some-text"},
			From: testPK,
			Seen: true,
		},
		{
			ID:          "2",
			LocalChatID: testPublicChatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: 2,
				Text:  "some-text"},
			From: testPK,
			Seen: false,
		},
		{
			ID:          "3",
			LocalChatID: testPublicChatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: 3,
				Text:  "some-text"},
			From: testPK,
			Seen: false,
		},
	})
	require.NoError(t, err)

	messageID, err = p.FirstUnseenMessageID(testPublicChatID)
	require.NoError(t, err)
	require.Equal(t, "2", messageID)
}

func TestLatestMessageByChatID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	var ids []string
	for i := 0; i < 10; i++ {
		id := strconv.Itoa(i)
		err := insertMinimalMessage(p, id)
		require.NoError(t, err)
		ids = append(ids, id)
	}

	id := strconv.Itoa(10)
	err = insertMinimalDeletedMessage(p, id)
	require.NoError(t, err)
	ids = append(ids, id)

	id = strconv.Itoa(11)
	err = insertMinimalDeletedForMeMessage(p, id)
	require.NoError(t, err)
	ids = append(ids, id)

	m, err := p.LatestMessageByChatID(testPublicChatID)
	require.NoError(t, err)
	require.Equal(t, m[0].ID, ids[9])
}

func TestOldestMessageWhisperTimestampByChatIDs(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	chatID := testPublicChatID

	timestamps, err := p.OldestMessageWhisperTimestampByChatIDs([]string{chatID})
	require.NoError(t, err)
	require.Equal(t, 0, len(timestamps))

	var messages []*common.Message
	for i := 0; i < 10; i++ {
		messages = append(messages, &common.Message{
			ID:          strconv.Itoa(i),
			LocalChatID: chatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: uint64(i),
			},
			WhisperTimestamp: uint64(i + 10),
			From:             testPK,
		})
	}

	err = p.SaveMessages(messages)
	require.NoError(t, err)

	timestamps, err = p.OldestMessageWhisperTimestampByChatIDs([]string{chatID})
	require.NoError(t, err)
	require.Equal(t, 1, len(timestamps))
	require.Equal(t, uint64(10), timestamps[chatID])
}

func TestPinMessageByChatID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := sqlitePersistence{db: db}
	chatID := "chat-with-pinned-messages"
	messagesCount := 1000
	pageSize := 5
	pinnedMessagesCount := 0

	var messages []*common.Message
	var pinMessages []*common.PinMessage
	for i := 0; i < messagesCount; i++ {
		messages = append(messages, &common.Message{
			ID:          strconv.Itoa(i),
			LocalChatID: chatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: uint64(i),
			},
			From: testPK,
		})

		// Pin this message
		if i%100 == 0 {
			from := testPK
			if i == 100 {
				from = "them"
			}

			pinMessage := common.NewPinMessage()
			pinMessage.ID = strconv.Itoa(i)
			pinMessage.LocalChatID = chatID
			pinMessage.From = from

			pinMessage.MessageId = strconv.Itoa(i)
			pinMessage.Clock = 111
			pinMessage.Pinned = true
			pinMessages = append(pinMessages, pinMessage)
			pinnedMessagesCount++

			if i%200 == 0 {
				// unpin a message
				unpinMessage := common.NewPinMessage()

				unpinMessage.ID = strconv.Itoa(i)
				unpinMessage.LocalChatID = chatID
				unpinMessage.From = testPK

				pinMessage.MessageId = strconv.Itoa(i)
				unpinMessage.Clock = 333
				unpinMessage.Pinned = false
				pinMessages = append(pinMessages, unpinMessage)
				pinnedMessagesCount--

				// pinned before the unpin
				pinMessage2 := common.NewPinMessage()
				pinMessage2.ID = strconv.Itoa(i)
				pinMessage2.LocalChatID = chatID
				pinMessage2.From = testPK

				pinMessage2.MessageId = strconv.Itoa(i)
				pinMessage2.Clock = 222
				pinMessage2.Pinned = true
				pinMessages = append(pinMessages, pinMessage2)
			}
		}

		// Add some other chats.
		if i%5 == 0 {
			messages = append(messages, &common.Message{
				ID:          strconv.Itoa(messagesCount + i),
				LocalChatID: "chat-without-pinned-messages",
				ChatMessage: &protobuf.ChatMessage{
					Clock: uint64(i),
				},

				From: testPK,
			})
		}
	}

	err = p.SaveMessages(messages)
	require.NoError(t, err)

	err = p.SavePinMessages(pinMessages)
	require.NoError(t, err)

	var (
		result []*common.PinnedMessage
		cursor string
		iter   int
	)
	for {
		var (
			items []*common.PinnedMessage
			err   error
		)

		items, cursor, err = p.PinnedMessageByChatID(chatID, cursor, pageSize)
		require.NoError(t, err)
		result = append(result, items...)

		iter++
		if len(cursor) == 0 || iter > messagesCount {
			break
		}
	}

	require.Equal(t, "", cursor) // for loop should exit because of cursor being empty
	require.EqualValues(t, pinnedMessagesCount, len(result))
	require.EqualValues(t, math.Ceil(float64(pinnedMessagesCount)/float64(pageSize)), iter)
	require.True(
		t,
		// Verify descending order.
		sort.SliceIsSorted(result, func(i, j int) bool {
			return result[i].Message.Clock > result[j].Message.Clock
		}),
	)

	require.Equal(t, "them", result[len(result)-1].PinnedBy)
	for i := 0; i < len(result)-1; i++ {
		require.Equal(t, testPK, result[i].PinnedBy)
	}

	// The Message itself should have the pinnedBy field
	pinnedMessageID := result[len(result)-1].Message.ID

	m, err := p.MessagesByIDs([]string{pinnedMessageID})
	require.NoError(t, err)
	require.Len(t, m, 1)
	require.Equal(t, "them", m[0].PinnedBy)

	msgs, _, err := p.MessageByChatID(chatID, "", cursor, 10, false)
	require.NoError(t, err)
	require.Len(t, msgs, 10)
	for _, msg := range msgs {
		if msg.ID == pinnedMessageID {
			require.Equal(t, "them", msg.PinnedBy)
		}
	}
}

func TestMessageReplies(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	chatID := testPublicChatID
	message1 := &common.Message{
		ID:          "id-1",
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{
			Text:  "content-1",
			Clock: uint64(1),
		},
		From: "1",
	}
	message2 := &common.Message{
		ID:          "id-2",
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{
			Text:       "content-2",
			Clock:      uint64(2),
			ResponseTo: "id-1",
		},

		From: "2",
	}

	message3 := &common.Message{
		ID:          "id-3",
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{
			Text:       "content-3",
			Clock:      uint64(3),
			ResponseTo: "non-existing",
		},
		From: "3",
	}

	// Message that is deleted
	message4 := &common.Message{
		ID:          "id-4",
		LocalChatID: chatID,
		Deleted:     true,
		ChatMessage: &protobuf.ChatMessage{
			Text:  "content-4",
			Clock: uint64(4),
		},
		From: "2",
	}

	// Message replied to a deleted message. It will not have QuotedMessage info
	message5 := &common.Message{
		ID:          "id-5",
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{
			Text:       "content-4",
			Clock:      uint64(5),
			ResponseTo: "id-4",
		},
		From: "3",
	}

	// messages := []*common.Message{message1, message2, message3}
	messages := []*common.Message{message1, message2, message3, message4, message5}

	err = p.SaveMessages(messages)
	require.NoError(t, err)

	retrievedMessages, _, err := p.MessageByChatID(chatID, "", "", 10, false)
	require.NoError(t, err)

	require.Equal(t, "non-existing", retrievedMessages[2].ResponseTo)
	require.Nil(t, retrievedMessages[2].QuotedMessage)

	require.Equal(t, "id-1", retrievedMessages[3].ResponseTo)
	require.Equal(t, &common.QuotedMessage{ID: "id-1", From: "1", Text: "content-1"}, retrievedMessages[3].QuotedMessage)

	require.Equal(t, "", retrievedMessages[4].ResponseTo)
	require.Nil(t, retrievedMessages[4].QuotedMessage)

	// We have a ResponseTo, but no QuotedMessage only gives the ID, From, and Deleted
	require.Equal(t, "id-4", retrievedMessages[0].ResponseTo)
	require.Equal(t, &common.QuotedMessage{ID: "id-4", Deleted: true, From: "2"}, retrievedMessages[0].QuotedMessage)
}

func TestMessageByChatIDWithTheSameClocks(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	chatID := testPublicChatID
	clockValues := []uint64{10, 10, 9, 9, 9, 11, 12, 11, 100000, 6, 4, 5, 5, 5, 5}
	count := len(clockValues)
	pageSize := 2

	var messages []*common.Message

	for i, clock := range clockValues {
		messages = append(messages, &common.Message{
			ID:          strconv.Itoa(i),
			LocalChatID: chatID,
			ChatMessage: &protobuf.ChatMessage{
				Clock: clock,
			},
			From: testPK,
		})
	}

	err = p.SaveMessages(messages)
	require.NoError(t, err)

	var (
		result []*common.Message
		cursor string
		iter   int
	)
	for {
		var (
			items []*common.Message
			err   error
		)

		items, cursor, err = p.MessageByChatID(chatID, "", cursor, pageSize, false)
		require.NoError(t, err)
		result = append(result, items...)

		iter++
		if cursor == "" || iter > count {
			break
		}
	}
	require.Empty(t, cursor) // for loop should exit because of cursor being empty
	require.Len(t, result, count)
	// Verify the order.
	expectedClocks := make([]uint64, len(clockValues))
	copy(expectedClocks, clockValues)
	sort.Slice(expectedClocks, func(i, j int) bool {
		return expectedClocks[i] > expectedClocks[j]
	})
	resultClocks := make([]uint64, 0, len(clockValues))
	for _, m := range result {
		resultClocks = append(resultClocks, m.Clock)
	}
	require.EqualValues(t, expectedClocks, resultClocks)
}

func TestDeleteMessageByID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "1"

	err = insertMinimalMessage(p, id)
	require.NoError(t, err)

	m, err := p.MessageByID(id)
	require.NoError(t, err)
	require.Equal(t, id, m.ID)

	err = p.DeleteMessage(m.ID)
	require.NoError(t, err)

	_, err = p.MessageByID(id)
	require.EqualError(t, err, "record not found")
}

func TestDeleteMessagesByChatID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	err = insertMinimalMessage(p, "1")
	require.NoError(t, err)

	err = insertMinimalMessage(p, "2")
	require.NoError(t, err)

	m, _, err := p.MessageByChatID(testPublicChatID, "", "", 10, false)
	require.NoError(t, err)
	require.Equal(t, 2, len(m))

	err = p.DeleteMessagesByChatID(testPublicChatID)
	require.NoError(t, err)

	m, _, err = p.MessageByChatID(testPublicChatID, "", "", 10, false)
	require.NoError(t, err)
	require.Equal(t, 0, len(m))

}

func TestDeletePinnedMessageByID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "1"

	err = insertMinimalMessage(p, id)
	require.NoError(t, err)

	m, err := p.MessageByID(id)
	require.NoError(t, err)
	require.Equal(t, id, m.ID)

	pinMessageProto := protobuf.PinMessage{
		ChatId:      testPublicChatID,
		MessageId:   m.ID,
		Pinned:      true,
		Clock:       2,
		MessageType: protobuf.MessageType_PUBLIC_GROUP,
	}

	pinMessage := &common.PinMessage{
		PinMessage: &pinMessageProto,
	}

	inserted, err := p.SavePinMessage(pinMessage)
	require.NoError(t, err)
	require.True(t, inserted)

	pinnedMsgs, _, err := p.PinnedMessageByChatID(testPublicChatID, "", 10)
	require.NoError(t, err)
	require.Len(t, pinnedMsgs, 1)

	err = p.DeleteMessage(m.ID)
	require.NoError(t, err)

	_, err = p.MessageByID(id)
	require.EqualError(t, err, "record not found")

	pinnedMsgs, _, err = p.PinnedMessageByChatID(testPublicChatID, "", 10)
	require.NoError(t, err)
	require.Len(t, pinnedMsgs, 0)
}

func TestSaveMessagesDoesNotCreateThreadFromThreadID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	threadID := "parent-message-id"
	replyID := "reply-message-id"

	err = p.SaveMessages([]*common.Message{{
		ID:          replyID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{
			Text:     "reply body",
			ThreadId: &threadID,
		},
	}})
	require.NoError(t, err)

	_, err = p.ThreadByID(testPublicChatID, threadID)
	require.ErrorIs(t, err, common.ErrRecordNotFound)
}

func TestMessageByIDHandlesNilThreadID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	err = p.SaveMessages([]*common.Message{{
		ID:          "message-id",
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{Text: "message body"},
	}})
	require.NoError(t, err)

	message, err := p.MessageByID("message-id")
	require.NoError(t, err)
	require.Nil(t, message.ThreadId)
}

func TestSaveMessagesCreatesAuthorizedThread(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	threadID := "parent-message-id"
	err = p.SaveMessages([]*common.Message{{
		ID:                               "reply-message-id",
		LocalChatID:                      testPublicChatID,
		From:                             testPK,
		ThreadMetadataCreationAuthorized: true,
		ChatMessage: &protobuf.ChatMessage{
			Text:     "reply body",
			ThreadId: &threadID,
		},
	}})
	require.NoError(t, err)

	thread, err := p.ThreadByID(testPublicChatID, threadID)
	require.NoError(t, err)
	require.Equal(t, "", thread.Name)
}

func TestSaveMessagesUpdatesEmptyThreadNameOnlyWhenEnabled(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	threadID := "parent-message-id"
	replyID := "reply-message-id"
	parentText := "  This   is a parent message title that is definitely longer than forty characters  "

	err = p.SaveMessages([]*common.Message{{
		ID:          replyID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{
			Text:     "reply body",
			ThreadId: &threadID,
		},
	}})
	require.NoError(t, err)

	err = p.UpsertThread(threadID, testPublicChatID, threadID, "")
	require.NoError(t, err)

	parentMessage := &common.Message{
		ID:          threadID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{Text: parentText},
	}

	err = p.SaveMessages([]*common.Message{parentMessage})
	require.NoError(t, err)

	thread, err := p.ThreadByID(testPublicChatID, threadID)
	require.NoError(t, err)
	require.Equal(t, "", thread.Name)

	err = p.SaveMessagesWithThreadNameUpdates([]*common.Message{parentMessage})
	require.NoError(t, err)

	thread, err = p.ThreadByID(testPublicChatID, threadID)
	require.NoError(t, err)
	expectedName, _ := common.NormalizeThreadName(parentText, true)
	require.Equal(t, expectedName, thread.Name)
}

func TestMessagesByThreadID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	threadID := "parent-message-id"
	secondThreadID := "another-parent"

	err = p.SaveMessages([]*common.Message{
		{
			ID:          "reply1",
			LocalChatID: testPublicChatID,
			From:        testPK,
			ChatMessage: &protobuf.ChatMessage{Text: "reply1", ThreadId: &threadID},
		},
		{
			ID:          "reply2",
			LocalChatID: testPublicChatID,
			From:        testPK,
			ChatMessage: &protobuf.ChatMessage{Text: "reply2", ThreadId: &threadID},
		},
		{
			ID:          "other-thread-reply",
			LocalChatID: testPublicChatID,
			From:        testPK,
			ChatMessage: &protobuf.ChatMessage{Text: "other", ThreadId: &secondThreadID},
		},
	})
	require.NoError(t, err)

	msgs, cursor, err := p.MessageByChatID(testPublicChatID, threadID, "", 10, false)
	require.NoError(t, err)
	require.Empty(t, cursor)
	require.Len(t, msgs, 2)
	for _, msg := range msgs {
		require.Equal(t, threadID, msg.GetThreadId())
	}

}

func TestSetThreadCreatorDoesNotReplaceExistingCreator(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	require.NoError(t, p.UpsertThread("thread-id", testPublicChatID, "parent-id", "Thread"))
	require.NoError(t, p.SetThreadCreator("thread-id", testPublicChatID, "first-creator"))
	require.NoError(t, p.SetThreadCreator("thread-id", testPublicChatID, "later-creator"))

	thread, err := p.ThreadByID(testPublicChatID, "thread-id")
	require.NoError(t, err)
	require.Equal(t, "first-creator", thread.CreatorID)
}

func TestCreateThreadFromExistingParent(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	parentID := "parent-message-id"
	parentText := "Hello world"

	// Parent already in DB
	err = p.SaveMessages([]*common.Message{{
		ID:          parentID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{Text: parentText},
	}})
	require.NoError(t, err)

	// Explicit thread creation path used by Messenger.CreateThread
	name := p.threadNameFromParentByID(parentID)
	err = p.UpsertThread(parentID, testPublicChatID, parentID, name)
	require.NoError(t, err)

	thread, err := p.ThreadByID(testPublicChatID, parentID)
	require.NoError(t, err)
	require.Equal(t, parentID, thread.ThreadID)
	require.Equal(t, parentID, thread.ParentMessageID)
	expectedName, _ := common.NormalizeThreadName(parentText, true)
	require.Equal(t, expectedName, thread.Name)
}

func TestCreateThreadFailsWhenParentMessageMissing(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	// threadNameFromParentByID still returns "" when parent is absent
	name := p.threadNameFromParentByID("not-yet-known")
	require.Equal(t, "", name)

	// Messenger.CreateThread rejects absent parents before calling UpsertThread;
	// verify that a thread is NOT created when the message is missing.
	_, err = p.ThreadByID(testPublicChatID, "not-yet-known")
	require.Error(t, err, "thread must not exist for a message that was never saved")
}

func TestCreateThreadFailsWhenAlreadyExists(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	parentID := "parent-message-id"

	// Parent already in DB
	err = p.SaveMessages([]*common.Message{{
		ID:          parentID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{Text: "Parent message"},
	}})
	require.NoError(t, err)

	// Create thread once
	name := p.threadNameFromParentByID(parentID)
	err = p.UpsertThread(parentID, testPublicChatID, parentID, name)
	require.NoError(t, err)

	// Thread now exists
	thread, err := p.ThreadByID(testPublicChatID, parentID)
	require.NoError(t, err)
	require.Equal(t, parentID, thread.ThreadID)

	// Attempting to upsert again should succeed (idempotent) but Messenger.CreateThread
	// should reject it by checking if thread exists first
	err = p.UpsertThread(parentID, testPublicChatID, parentID, name)
	require.NoError(t, err) // UpsertThread is idempotent at the persistence layer
}

func TestDeleteParentMessageKeepsThreadMetadata(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	threadID := "parent-message-id"

	err = p.SaveMessages([]*common.Message{{
		ID:          threadID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{Text: "Parent title"},
	}})
	require.NoError(t, err)

	err = p.UpsertThread(threadID, testPublicChatID, threadID, "Parent title")
	require.NoError(t, err)

	err = p.SaveMessages([]*common.Message{{
		ID:          "reply-message-id",
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{Text: "reply body", ThreadId: &threadID},
	}})
	require.NoError(t, err)

	err = p.DeleteMessage(threadID)
	require.NoError(t, err)

	thread, err := p.ThreadByID(testPublicChatID, threadID)
	require.NoError(t, err)
	require.Equal(t, threadID, thread.ThreadID)
}

func TestMarkMessageSeen(t *testing.T) {
	chatID := "test-chat"
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "1"

	err = insertMinimalMessage(p, id)
	require.NoError(t, err)

	m, err := p.MessageByID(id)
	require.NoError(t, err)
	require.False(t, m.Seen)

	count, countWithMention, err := p.MarkMessagesSeen(chatID, []string{m.ID})
	require.NoError(t, err)
	require.Equal(t, uint64(1), count)
	require.Equal(t, uint64(0), countWithMention)

	m, err = p.MessageByID(id)
	require.NoError(t, err)
	require.True(t, m.Seen)
}

func TestUpdateMessageOutgoingStatus(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "1"

	err = insertMinimalMessage(p, id)
	require.NoError(t, err)

	err = p.UpdateMessageOutgoingStatus(id, "new-status")
	require.NoError(t, err)

	m, err := p.MessageByID(id)
	require.NoError(t, err)
	require.Equal(t, "new-status", m.OutgoingStatus)
}

func TestMessagesIDsByType(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	ids, err := p.RawMessagesIDsByType(protobuf.ApplicationMetadataMessage_CHAT_MESSAGE)
	require.NoError(t, err)
	require.Empty(t, ids)

	err = p.SaveRawMessage(minimalRawMessage("chat-message-id", protobuf.ApplicationMetadataMessage_CHAT_MESSAGE))
	require.NoError(t, err)
	ids, err = p.RawMessagesIDsByType(protobuf.ApplicationMetadataMessage_CHAT_MESSAGE)
	require.NoError(t, err)
	require.Equal(t, 1, len(ids))
	require.Equal(t, "chat-message-id", ids[0])

	ids, err = p.RawMessagesIDsByType(protobuf.ApplicationMetadataMessage_EMOJI_REACTION)
	require.NoError(t, err)
	require.Empty(t, ids)

	err = p.SaveRawMessage(minimalRawMessage("emoji-message-id", protobuf.ApplicationMetadataMessage_EMOJI_REACTION))
	require.NoError(t, err)
	ids, err = p.RawMessagesIDsByType(protobuf.ApplicationMetadataMessage_EMOJI_REACTION)
	require.NoError(t, err)
	require.Equal(t, 1, len(ids))
	require.Equal(t, "emoji-message-id", ids[0])
}

func TestExpiredMessagesIDs(t *testing.T) {
	messageResendMaxCount := 30
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	ids, err := p.ExpiredMessagesIDs(messageResendMaxCount)
	require.NoError(t, err)
	require.Empty(t, ids)

	//save expired emoji message
	rawEmojiReaction := minimalRawMessage("emoji-message-id", protobuf.ApplicationMetadataMessage_EMOJI_REACTION)
	rawEmojiReaction.Sent = false
	err = p.SaveRawMessage(rawEmojiReaction)
	require.NoError(t, err)

	//make sure it appered in expired emoji reactions list
	ids, err = p.ExpiredMessagesIDs(messageResendMaxCount)
	require.NoError(t, err)
	require.Equal(t, 1, len(ids))

	//save non-expired emoji reaction
	rawEmojiReaction2 := minimalRawMessage("emoji-message-id2", protobuf.ApplicationMetadataMessage_EMOJI_REACTION)
	rawEmojiReaction2.Sent = true
	err = p.SaveRawMessage(rawEmojiReaction2)
	require.NoError(t, err)

	//make sure it didn't appear in expired emoji reactions list
	ids, err = p.ExpiredMessagesIDs(messageResendMaxCount)
	require.NoError(t, err)
	require.Equal(t, 1, len(ids))
}

func TestDontOverwriteSentStatus(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	//save rawMessage
	rawMessage := minimalRawMessage("chat-message-id", protobuf.ApplicationMetadataMessage_CHAT_MESSAGE)
	rawMessage.Sent = true
	err = p.SaveRawMessage(rawMessage)
	require.NoError(t, err)

	rawMessage.Sent = false
	err = p.SaveRawMessage(rawMessage)
	require.NoError(t, err)

	m, err := p.RawMessageByID(rawMessage.ID)
	require.NoError(t, err)

	require.True(t, m.Sent)
}

func TestPersistenceEmojiReactions(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	// reverse order as we use DESC
	id1 := "1"
	id2 := "2"
	id3 := "3"

	from1 := "from-1"
	from2 := "from-2"
	from3 := "from-3"

	chatID := testPublicChatID

	err = insertMinimalMessage(p, id1)
	require.NoError(t, err)

	err = insertMinimalMessage(p, id2)
	require.NoError(t, err)

	err = insertMinimalMessage(p, id3)
	require.NoError(t, err)

	// Insert normal emoji reaction
	reaction := &EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     1,
			MessageId: id3,
			ChatId:    chatID,
			Emoji:     "😀",
		},
		LocalChatID: chatID,
		From:        from1,
	}
	require.NoError(t, p.SaveEmojiReaction(reaction))

	// Retract emoji reaction
	retractedReaction := &EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     2,
			MessageId: id3,
			ChatId:    chatID,
			Emoji:     "😀",
			Retracted: true,
		},
		LocalChatID: chatID,
		From:        from1,
	}
	require.NoError(t, p.SaveEmojiReaction(retractedReaction))

	require.Equal(t, reaction.ID(), retractedReaction.ID())

	// Insert old emoji reaction (with only type)
	require.NoError(t, p.SaveEmojiReaction(&EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     2,
			MessageId: id3,
			ChatId:    chatID,
			Type:      protobuf.EmojiReaction_SAD,
		},
		LocalChatID: chatID,
		From:        from1,
	}))

	// Insert retracted emoji reaction
	require.NoError(t, p.SaveEmojiReaction(&EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     2,
			MessageId: id3,
			ChatId:    chatID,
			Type:      protobuf.EmojiReaction_SAD,
			Retracted: true,
		},
		LocalChatID: chatID,
		From:        from2,
	}))

	// Insert retracted emoji reaction out of pagination
	require.NoError(t, p.SaveEmojiReaction(&EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     1,
			MessageId: id1,
			ChatId:    chatID,
			Type:      protobuf.EmojiReaction_SAD,
		},
		LocalChatID: chatID,
		From:        from2,
	}))

	// Insert retracted emoji reaction out of pagination
	require.NoError(t, p.SaveEmojiReaction(&EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     1,
			MessageId: id1,
			ChatId:    chatID,
			Type:      protobuf.EmojiReaction_SAD,
		},
		LocalChatID: chatID,
		From:        from3,
	}))

	// Wrong local chat id
	require.NoError(t, p.SaveEmojiReaction(&EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     1,
			MessageId: id1,
			ChatId:    chatID,
			Type:      protobuf.EmojiReaction_LOVE,
		},
		LocalChatID: "wrong-chat-id",
		From:        from3,
	}))

	reactions, err := p.EmojiReactionsByChatID(chatID, "", "", 1, false)
	require.NoError(t, err)
	require.Len(t, reactions, 1)
	require.Equal(t, id3, reactions[0].MessageId)

	// Try with a cursor
	_, cursor, err := p.MessageByChatID(chatID, "", "", 1, false)
	require.NoError(t, err)

	reactions, err = p.EmojiReactionsByChatID(chatID, "", cursor, 2, false)
	require.NoError(t, err)
	require.Len(t, reactions, 2)
	require.Equal(t, id1, reactions[0].MessageId)
	require.Equal(t, id1, reactions[1].MessageId)
}

func TestPersistenceEmojiReactionsThreads(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	chatID := testPublicChatID
	threadID := "parent-message-id"

	baseMessageID := "base-1"
	threadMessageID := "thread-1"

	require.NoError(t, insertMinimalMessage(p, baseMessageID))
	require.NoError(t, insertMinimalThreadMessage(p, threadMessageID, threadID))

	require.NoError(t, p.SaveEmojiReaction(&EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     1,
			MessageId: baseMessageID,
			ChatId:    chatID,
			Emoji:     "\U0001F600",
		},
		LocalChatID: chatID,
		From:        "from-1",
	}))

	require.NoError(t, p.SaveEmojiReaction(&EmojiReaction{
		EmojiReaction: &protobuf.EmojiReaction{
			Clock:     2,
			MessageId: threadMessageID,
			ChatId:    chatID,
			Emoji:     "\U0001F601",
		},
		LocalChatID: chatID,
		From:        "from-2",
	}))

	// A thread query returns only the thread's reactions.
	reactions, err := p.EmojiReactionsByChatID(chatID, threadID, "", 10, true)
	require.NoError(t, err)
	require.Len(t, reactions, 1)
	require.Equal(t, threadMessageID, reactions[0].MessageId)

	// With threads enabled the base chat excludes thread reactions.
	reactions, err = p.EmojiReactionsByChatID(chatID, "", "", 10, true)
	require.NoError(t, err)
	require.Len(t, reactions, 1)
	require.Equal(t, baseMessageID, reactions[0].MessageId)

	// With threads disabled thread messages are ordinary messages, so both come back.
	reactions, err = p.EmojiReactionsByChatID(chatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, reactions, 2)
}

func openTestDB() (*sql.DB, error) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	if err != nil {
		return nil, err
	}

	return db, sqlite.Migrate(db)
}

func insertMinimalMessage(p *sqlitePersistence, id string) error {
	return p.SaveMessages([]*common.Message{{
		ID:          id,
		LocalChatID: testPublicChatID,
		ChatMessage: &protobuf.ChatMessage{Text: "some-text"},
		From:        testPK,
	}})
}

func insertMinimalThreadMessage(p *sqlitePersistence, id string, threadID string) error {
	return p.SaveMessages([]*common.Message{{
		ID:          id,
		LocalChatID: testPublicChatID,
		ChatMessage: &protobuf.ChatMessage{Text: "some-text", ThreadId: &threadID},
		From:        testPK,
	}})
}

func insertMinimalDeletedMessage(p *sqlitePersistence, id string) error {
	return p.SaveMessages([]*common.Message{{
		ID:          id,
		Deleted:     true,
		LocalChatID: testPublicChatID,
		ChatMessage: &protobuf.ChatMessage{Text: "some-text"},
		From:        testPK,
	}})
}

func insertMinimalDeletedForMeMessage(p *sqlitePersistence, id string) error {
	return p.SaveMessages([]*common.Message{{
		ID:           id,
		DeletedForMe: true,
		LocalChatID:  testPublicChatID,
		ChatMessage:  &protobuf.ChatMessage{Text: "some-text"},
		From:         testPK,
	}})
}

func insertDiscordMessageWithAttachments(p *sqlitePersistence, id string, discordMessageID string) error {
	err := insertMinimalDiscordMessage(p, id, discordMessageID)
	if err != nil {
		return err
	}

	attachment := &protobuf.DiscordMessageAttachment{
		Id:        "1",
		MessageId: discordMessageID,
		Url:       "https://does-not-exist.com",
		Payload:   []byte{1, 2, 3, 4},
	}

	attachment2 := &protobuf.DiscordMessageAttachment{
		Id:        "2",
		MessageId: discordMessageID,
		Url:       "https://does-not-exist.com",
		Payload:   []byte{5, 6, 7, 8},
	}

	return p.SaveDiscordMessageAttachments([]*protobuf.DiscordMessageAttachment{
		attachment,
		attachment2,
	})
}

func insertMinimalDiscordMessage(p *sqlitePersistence, id string, discordMessageID string) error {
	discordMessage := &protobuf.DiscordMessage{
		Id:        discordMessageID,
		Type:      "Default",
		Timestamp: "123456",
		Content:   "This is the message",
		Author: &protobuf.DiscordMessageAuthor{
			Id: "2",
		},
		Reference: &protobuf.DiscordMessageReference{},
	}

	err := p.SaveDiscordMessage(discordMessage)
	if err != nil {
		return err
	}

	return p.SaveMessages([]*common.Message{{
		ID:          id,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{
			Text:        "some-text",
			ContentType: protobuf.ChatMessage_DISCORD_MESSAGE,
			ChatId:      testPublicChatID,
			Payload: &protobuf.ChatMessage_DiscordMessage{
				DiscordMessage: discordMessage,
			},
		},
	}})
}

func minimalRawMessage(id string, messageType protobuf.ApplicationMetadataMessage_Type) *common.RawMessage {
	return &common.RawMessage{
		ID:          id,
		LocalChatID: "test-chat",
		MessageType: messageType,
	}
}

// Regression test making sure that if audio_duration_ms is null, no error is thrown
func TestMessagesAudioDurationMsNull(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	id := "message-id-1"

	err = insertMinimalMessage(p, id)
	require.NoError(t, err)

	_, err = p.db.Exec("UPDATE user_messages SET audio_duration_ms = NULL")
	require.NoError(t, err)

	m, err := p.MessagesByIDs([]string{id})
	require.NoError(t, err)
	require.Len(t, m, 1)

	m, _, err = p.MessageByChatID(testPublicChatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, m, 1)
}

func TestSaveChat(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	chat := CreatePublicChat("test-chat", &testTimeSource{})
	chat.LastMessage = common.NewMessage()
	chat.LastOwnMessageTimestamp = 1234567890
	err = p.SaveChat(*chat)
	require.NoError(t, err)

	retrievedChat, err := p.Chat(chat.ID)
	require.NoError(t, err)
	require.Equal(t, chat, retrievedChat)
	require.Equal(t, int64(1234567890), retrievedChat.LastOwnMessageTimestamp)

	chats, err := p.Chats()
	require.NoError(t, err)
	require.Len(t, chats, 1)
	require.Equal(t, int64(1234567890), chats[0].LastOwnMessageTimestamp)
}

func TestSaveMentions(t *testing.T) {
	chatID := testPublicChatID
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	pkString := types.EncodeHex(crypto.FromECDSAPub(&key.PublicKey))

	message := common.Message{
		ID:          "1",
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{Text: "some-text"},
		From:        testPK,
		Mentions:    []string{pkString},
	}

	err = p.SaveMessages([]*common.Message{&message})
	require.NoError(t, err)

	retrievedMessages, _, err := p.MessageByChatID(chatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, retrievedMessages, 1)
	require.Len(t, retrievedMessages[0].Mentions, 1)
	require.Equal(t, retrievedMessages[0].Mentions, message.Mentions)
}

func TestSqlitePersistence_GetWhenChatIdentityLastPublished(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	chatID := "0xabcd1234"
	hash := []byte{0x1}
	now := time.Now().Unix()

	err = p.SaveWhenChatIdentityLastPublished(chatID, hash)
	require.NoError(t, err)

	ts, actualHash, err := p.GetWhenChatIdentityLastPublished(chatID)
	require.NoError(t, err)

	// Check that the save happened in the last 2 seconds
	diff := ts - now
	require.LessOrEqual(t, diff, int64(2))

	require.True(t, bytes.Equal(hash, actualHash))

	// Require unsaved values to be zero
	ts2, actualHash2, err := p.GetWhenChatIdentityLastPublished("0xdeadbeef")
	require.NoError(t, err)
	require.Exactly(t, int64(0), ts2)
	require.Nil(t, actualHash2)
}

func TestContactBioPersistence(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	contactID := types.EncodeHex(crypto.FromECDSAPub(&key.PublicKey))
	contactBio := "A contact bio description"

	err = p.SaveContact(&contacts.Contact{ID: contactID, Bio: contactBio}, nil)
	require.NoError(t, err)

	contacts, err := p.Contacts()
	require.NoError(t, err)
	require.Len(t, contacts, 1)
	require.Equal(t, contactBio, contacts[0].Bio)
}

func TestContactBioPersistenceDefaults(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	contactID := types.EncodeHex(crypto.FromECDSAPub(&key.PublicKey))

	err = p.SaveContact(&contacts.Contact{ID: contactID}, nil)
	require.NoError(t, err)

	contacts, err := p.Contacts()
	require.NoError(t, err)
	require.Len(t, contacts, 1)
	require.Equal(t, "", contacts[0].Bio)
}

func TestUpdateContactChatIdentity(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	contactID := types.EncodeHex(crypto.FromECDSAPub(&key.PublicKey))

	err = p.SaveContact(&contacts.Contact{ID: contactID}, nil)
	require.NoError(t, err)

	jpegType := []byte{0xff, 0xd8, 0xff, 0x1}
	identityImages := make(map[string]*protobuf.IdentityImage)
	identityImages["large"] = &protobuf.IdentityImage{
		Payload:     jpegType,
		SourceType:  protobuf.IdentityImage_RAW_PAYLOAD,
		ImageFormat: protobuf.ImageFormat_PNG,
	}

	identityImages["small"] = &protobuf.IdentityImage{
		Payload:     jpegType,
		SourceType:  protobuf.IdentityImage_RAW_PAYLOAD,
		ImageFormat: protobuf.ImageFormat_PNG,
	}

	toArrayOfPointers := func(array []protobuf.SocialLink) (result []*protobuf.SocialLink) {
		result = make([]*protobuf.SocialLink, len(array))
		for i := range array {
			result[i] = &array[i]
		}
		return
	}

	chatIdentity := &protobuf.ChatIdentity{
		Clock:  1,
		Images: identityImages,
		SocialLinks: toArrayOfPointers([]protobuf.SocialLink{
			{
				Text: "Personal Site",
				Url:  "status.im",
			},
			{
				Text: "Twitter",
				Url:  "Status_ico",
			},
		}),
	}

	clockUpdated, imagesUpdated, err := p.UpdateContactChatIdentity(contactID, chatIdentity)
	require.NoError(t, err)
	require.True(t, clockUpdated)
	require.True(t, imagesUpdated)

	// Save again same clock and data
	clockUpdated, imagesUpdated, err = p.UpdateContactChatIdentity(contactID, chatIdentity)
	require.NoError(t, err)
	require.False(t, clockUpdated)
	require.False(t, imagesUpdated)

	// Save again newer clock and no images
	chatIdentity.Clock = 2
	chatIdentity.Images = make(map[string]*protobuf.IdentityImage)
	clockUpdated, imagesUpdated, err = p.UpdateContactChatIdentity(contactID, chatIdentity)
	require.NoError(t, err)
	require.True(t, clockUpdated)
	require.True(t, imagesUpdated)

	contacts, err := p.Contacts()
	require.NoError(t, err)
	require.Len(t, contacts, 1)

	require.Len(t, contacts[0].Images, 0)
}

func TestRemovedProfileImage(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	contactID := types.EncodeHex(crypto.FromECDSAPub(&key.PublicKey))

	err = p.SaveContact(&contacts.Contact{ID: contactID}, nil)
	require.NoError(t, err)

	jpegType := []byte{0xff, 0xd8, 0xff, 0x1}
	identityImages := make(map[string]*protobuf.IdentityImage)
	identityImages["large"] = &protobuf.IdentityImage{
		Payload:     jpegType,
		SourceType:  protobuf.IdentityImage_RAW_PAYLOAD,
		ImageFormat: protobuf.ImageFormat_PNG,
	}

	identityImages["small"] = &protobuf.IdentityImage{
		Payload:     jpegType,
		SourceType:  protobuf.IdentityImage_RAW_PAYLOAD,
		ImageFormat: protobuf.ImageFormat_PNG,
	}

	chatIdentity := &protobuf.ChatIdentity{
		Clock:  1,
		Images: identityImages,
	}

	clockUpdated, imagesUpdated, err := p.UpdateContactChatIdentity(contactID, chatIdentity)
	require.NoError(t, err)
	require.True(t, clockUpdated)
	require.True(t, imagesUpdated)

	contacts, err := p.Contacts()
	require.NoError(t, err)
	require.Len(t, contacts, 1)
	require.Len(t, contacts[0].Images, 2)

	emptyChatIdentity := &protobuf.ChatIdentity{
		Clock:  1,
		Images: nil,
	}

	clockUpdated, imagesUpdated, err = p.UpdateContactChatIdentity(contactID, emptyChatIdentity)
	require.NoError(t, err)
	require.False(t, clockUpdated)
	require.True(t, imagesUpdated)

	contacts, err = p.Contacts()
	require.NoError(t, err)
	require.Len(t, contacts, 1)
	require.Len(t, contacts[0].Images, 0)
}

func TestSaveLinks(t *testing.T) {
	chatID := testPublicChatID
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	require.NoError(t, err)

	message := common.Message{
		ID:          "1",
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{Text: "some-text"},
		From:        testPK,
		Links:       []string{"https://github.com/status-im/status-mobile"},
	}

	err = p.SaveMessages([]*common.Message{&message})
	require.NoError(t, err)

	retrievedMessages, _, err := p.MessageByChatID(chatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, retrievedMessages, 1)
	require.Len(t, retrievedMessages[0].Links, 1)
	require.Equal(t, retrievedMessages[0].Links, message.Links)
}

func TestSaveWithUnfurledLinks(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	require.NoError(t, err)

	chatID := testPublicChatID
	message := common.Message{
		ID:          "1",
		LocalChatID: chatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{
			Text: "some-text",
			UnfurledLinks: []*protobuf.UnfurledLink{
				{
					Type:             protobuf.UnfurledLink_LINK,
					Url:              "https://github.com",
					Title:            "Build software better, together",
					Description:      "GitHub is where people build software.",
					ThumbnailPayload: []byte("abc"),
				},
				{
					Type:             protobuf.UnfurledLink_LINK,
					Url:              "https://www.youtube.com/watch?v=mzOyYtfXkb0",
					Title:            "Status Town Hall #67 - 12 October 2020",
					Description:      "",
					ThumbnailPayload: []byte("def"),
				},
			},
		},
	}

	err = p.SaveMessages([]*common.Message{&message})
	require.NoError(t, err)

	mgs, _, err := p.MessageByChatID(chatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, mgs, 1)
	require.Len(t, mgs[0].UnfurledLinks, 2)
	require.Equal(t, mgs[0].UnfurledLinks, message.UnfurledLinks)
}

func TestHideMessage(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	chatID := testPublicChatID
	message := &common.Message{
		ID:          "id-1",
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{
			Text:  "content-1",
			Clock: uint64(1),
		},
		From: "1",
	}

	messages := []*common.Message{message}

	err = p.SaveMessages(messages)
	require.NoError(t, err)

	err = p.HideMessage(message.ID)
	require.NoError(t, err)

	var actualHidden, actualSeen bool
	err = p.db.QueryRow("SELECT hide, seen FROM user_messages WHERE id = ?", message.ID).Scan(&actualHidden, &actualSeen)

	require.NoError(t, err)
	require.True(t, actualHidden)
	require.True(t, actualSeen)
}

func TestDeactivatePublicChat(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	publicChatID := "public-chat-id"
	var currentClockValue uint64 = 10

	timesource := &testTimeSource{}
	lastMessage := common.Message{
		ID:          "0x01",
		LocalChatID: publicChatID,
		ChatMessage: &protobuf.ChatMessage{Text: "some-text"},
		From:        testPK,
	}
	lastMessage.Clock = 20

	require.NoError(t, p.SaveMessages([]*common.Message{&lastMessage}))

	publicChat := CreatePublicChat(publicChatID, timesource)
	publicChat.LastMessage = &lastMessage
	publicChat.UnviewedMessagesCount = 1

	err = p.DeactivateChat(publicChat, currentClockValue, true)

	// It does not set deleted at for a public chat
	require.NoError(t, err)
	require.Equal(t, uint64(0), publicChat.DeletedAtClockValue)

	// It sets the lastMessage to nil
	require.Nil(t, publicChat.LastMessage)

	// It sets unviewed messages count
	require.Equal(t, uint(0), publicChat.UnviewedMessagesCount)

	// It sets active as false
	require.False(t, publicChat.Active)

	// It deletes messages
	messages, _, err := p.MessageByChatID(publicChatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, messages, 0)

	// Reload chat to make sure it has been save
	dbChat, err := p.Chat(publicChatID)

	require.NoError(t, err)
	require.NotNil(t, dbChat)

	// Same checks on the chat pulled from the db
	// It does not set deleted at for a public chat
	require.NoError(t, err)
	require.Equal(t, uint64(0), dbChat.DeletedAtClockValue)

	// It sets the lastMessage to nil
	require.Nil(t, dbChat.LastMessage)

	// It sets unviewed messages count
	require.Equal(t, uint(0), dbChat.UnviewedMessagesCount)

	// It sets active as false
	require.False(t, dbChat.Active)
}

func TestDeactivateOneToOneChat(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	pkString := types.EncodeHex(crypto.FromECDSAPub(&key.PublicKey))

	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	var currentClockValue uint64 = 10

	timesource := &testTimeSource{}

	chat := CreateOneToOneChat(pkString, &key.PublicKey, timesource)

	lastMessage := common.Message{
		ID:          "0x01",
		LocalChatID: chat.ID,
		ChatMessage: &protobuf.ChatMessage{Text: "some-text"},
		From:        testPK,
	}
	lastMessage.Clock = 20

	require.NoError(t, p.SaveMessages([]*common.Message{&lastMessage}))

	chat.LastMessage = &lastMessage
	chat.UnviewedMessagesCount = 1

	err = p.DeactivateChat(chat, currentClockValue, true)

	// It does set deleted at for a public chat
	require.NoError(t, err)
	require.NotEqual(t, uint64(0), chat.DeletedAtClockValue)

	// It sets the lastMessage to nil
	require.Nil(t, chat.LastMessage)

	// It sets unviewed messages count
	require.Equal(t, uint(0), chat.UnviewedMessagesCount)

	// It sets active as false
	require.False(t, chat.Active)

	// It deletes messages
	messages, _, err := p.MessageByChatID(chat.ID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, messages, 0)

	// Reload chat to make sure it has been save
	dbChat, err := p.Chat(chat.ID)

	require.NoError(t, err)
	require.NotNil(t, dbChat)

	// Same checks on the chat pulled from the db
	// It does set deleted at for a public chat
	require.NoError(t, err)
	require.NotEqual(t, uint64(0), dbChat.DeletedAtClockValue)

	// It sets the lastMessage to nil
	require.Nil(t, dbChat.LastMessage)

	// It sets unviewed messages count
	require.Equal(t, uint(0), dbChat.UnviewedMessagesCount)

	// It sets active as false
	require.False(t, dbChat.Active)
}

func TestSaveCommunityChat(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	chat := &Chat{
		ID:          "test-community-chat-id",
		Name:        "test-community-chat-name",
		Description: "test-community-chat-description",
		Color:       "#000000",
		Emoji:       "test-emoji",
		Active:      true,
		Timestamp:   1,
		// LastClockValue:        1,
		DeletedAtClockValue:      0,
		ReadMessagesAtClockValue: 0,
		UnviewedMessagesCount:    0,
		UnviewedMentionsCount:    0,
		LastMessage:              nil,
		Members:                  []ChatMember{},
		MembershipUpdates:        nil,
		Muted:                    false,
		MuteTill:                 time.Time{},
		InvitationAdmin:          "",
		ReceivedInvitationAdmin:  "",
		Profile:                  "",
		CommunityID:              "test-community-id",
		Joined:                   0,
		SyncedTo:                 0,
		SyncedFrom:               0,
		FirstMessageTimestamp:    0,
		Highlight:                false,
		Base64Image:              "",
		HideIfPermissionsNotMet:  false,
	}

	chat.LastMessage = common.NewMessage()
	err = p.SaveChat(*chat)
	require.NoError(t, err)

	retrievedChat, err := p.Chat(chat.ID)
	require.NoError(t, err)
	require.Equal(t, chat, retrievedChat)
}

func TestSaveDiscordMessageAuthor(t *testing.T) {

	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	testAuthor := &protobuf.DiscordMessageAuthor{
		Id:                 "1",
		Name:               "Testuser",
		Discriminator:      "1234",
		Nickname:           "User",
		AvatarUrl:          "http://example.com/profile.jpg",
		AvatarImagePayload: []byte{1, 2, 3},
	}

	require.NoError(t, p.SaveDiscordMessageAuthor(testAuthor))

	exists, err := p.HasDiscordMessageAuthor("1")
	require.NoError(t, err)
	require.True(t, exists)
	author, err := p.GetDiscordMessageAuthorByID("1")
	require.NoError(t, err)
	require.Equal(t, author.Id, testAuthor.Id)
	require.Equal(t, author.Name, testAuthor.Name)
}

func TestGetDiscordMessageAuthorImagePayloadByID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	testAuthor := &protobuf.DiscordMessageAuthor{
		Id:                 "1",
		Name:               "Testuser",
		Discriminator:      "1234",
		Nickname:           "User",
		AvatarUrl:          "http://example.com/profile.jpg",
		AvatarImagePayload: []byte{1, 2, 3},
	}

	require.NoError(t, p.SaveDiscordMessageAuthor(testAuthor))

	payload, err := p.GetDiscordMessageAuthorImagePayloadByID("1")
	require.NoError(t, err)

	require.Equal(t, testAuthor.AvatarImagePayload, payload)
}

func TestSaveDiscordMessage(t *testing.T) {

	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	require.NoError(t, p.SaveDiscordMessage(&protobuf.DiscordMessage{
		Id:        "1",
		Type:      "Default",
		Timestamp: "123456",
		Content:   "This is the message",
		Author: &protobuf.DiscordMessageAuthor{
			Id: "2",
		},
		Reference: &protobuf.DiscordMessageReference{},
	}))

	require.NoError(t, err)
}

func TestSaveDiscordMessages(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	for i := 0; i < 10; i++ {
		id := strconv.Itoa(i)
		err := insertMinimalDiscordMessage(p, id, id)
		require.NoError(t, err)

		m, err := p.MessageByID(id)
		require.NoError(t, err)
		dm := m.GetDiscordMessage()
		require.NotNil(t, dm)
		require.EqualValues(t, id, dm.Id)
		require.EqualValues(t, "2", dm.Author.Id)
	}
}

func TestUpdateDiscordMessageAuthorImage(t *testing.T) {

	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	require.NoError(t, p.SaveDiscordMessageAuthor(&protobuf.DiscordMessageAuthor{
		Id:            "1",
		Name:          "Testuser",
		Discriminator: "1234",
		Nickname:      "User",
		AvatarUrl:     "http://example.com/profile.jpg",
	}))

	exists, err := p.HasDiscordMessageAuthor("1")
	require.NoError(t, err)
	require.True(t, exists)

	err = p.UpdateDiscordMessageAuthorImage("1", []byte{0, 1, 2, 3})
	require.NoError(t, err)
	payload, err := p.GetDiscordMessageAuthorImagePayloadByID("1")
	require.NoError(t, err)
	require.Equal(t, []byte{0, 1, 2, 3}, payload)
}

func TestCountActiveChattersInCommunity(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	channel1 := Chat{
		ID:          "channel1",
		Name:        "channel1",
		CommunityID: "testCommunity",
	}

	channel2 := Chat{
		ID:          "channel2",
		Name:        "channel2",
		CommunityID: "testCommunity",
	}

	require.NoError(t, p.SaveChat(channel1))
	require.NoError(t, p.SaveChat(channel2))

	fillChatWithMessages := func(chat *Chat, offset int) {
		count := 5
		var messages []*common.Message
		for i := 0; i < count; i++ {
			messages = append(messages, &common.Message{
				ID:          fmt.Sprintf("%smsg%d", chat.Name, i),
				LocalChatID: chat.ID,
				ChatMessage: &protobuf.ChatMessage{
					Clock:     uint64(i),
					Timestamp: uint64(i + offset),
				},
				From: fmt.Sprintf("user%d", i),
			})
		}
		require.NoError(t, p.SaveMessages(messages))
	}

	// timestamp/user/msgID
	// channel1: 0/user0/channel1msg0 1/user1/channel1msg1 2/user2/channel1msg2 3/user3/channel1msg3 4/user4/channel1msg4
	// channel2: 3/user0/channel2msg0 4/user1/channel2msg1 5/user2/channel2msg2 6/user3/channel2msg3 7/user4/channel2msg4
	fillChatWithMessages(&channel1, 0)
	fillChatWithMessages(&channel2, 3)

	checker := func(activeAfterTimestamp int64, expected uint) {
		result, err := p.CountActiveChattersInCommunity("testCommunity", activeAfterTimestamp)
		require.NoError(t, err)
		require.Equal(t, expected, result)
	}
	checker(0, 5)
	checker(3, 5)
	checker(4, 4)
	checker(5, 3)
	checker(6, 2)
	checker(7, 1)
	checker(8, 0)
}

func TestSaveBridgeMessage(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	require.NoError(t, err)

	bridgeMessage := &protobuf.BridgeMessage{
		BridgeName:      "discord",
		UserName:        "joe",
		Content:         "abc",
		UserAvatar:      "data:image/png;base64,iVBO...",
		UserID:          "123",
		MessageID:       "456",
		ParentMessageID: "789",
	}

	const msgID = "123"
	err = p.SaveMessages([]*common.Message{{
		ID:          msgID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{
			Text:        "some-text",
			ContentType: protobuf.ChatMessage_BRIDGE_MESSAGE,
			ChatId:      testPublicChatID,
			Payload: &protobuf.ChatMessage_BridgeMessage{
				BridgeMessage: bridgeMessage,
			},
		},
	}})

	require.NoError(t, err)

	retrievedMessages, _, err := p.MessageByChatID(testPublicChatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, retrievedMessages, 1)
	require.Equal(t, "discord", retrievedMessages[0].GetBridgeMessage().BridgeName)
	require.Equal(t, "joe", retrievedMessages[0].GetBridgeMessage().UserName)
	require.Equal(t, "abc", retrievedMessages[0].GetBridgeMessage().Content)
	require.Equal(t, "data:image/png;base64,iVBO...", retrievedMessages[0].GetBridgeMessage().UserAvatar)
	require.Equal(t, "123", retrievedMessages[0].GetBridgeMessage().UserID)
	require.Equal(t, "456", retrievedMessages[0].GetBridgeMessage().MessageID)
	require.Equal(t, "789", retrievedMessages[0].GetBridgeMessage().ParentMessageID)
}

func insertMinimalBridgeMessage(p *sqlitePersistence, messageID string, bridgeMessageID string, bridgeMessageParentID string) error {

	bridgeMessage := &protobuf.BridgeMessage{
		BridgeName:      "discord",
		UserName:        "joe",
		Content:         "abc",
		UserAvatar:      "data:image/png;base64,iVBO...",
		UserID:          "123",
		MessageID:       bridgeMessageID,
		ParentMessageID: bridgeMessageParentID,
	}

	return p.SaveMessages([]*common.Message{{
		ID:          messageID,
		LocalChatID: testPublicChatID,
		From:        testPK,
		ChatMessage: &protobuf.ChatMessage{
			Text:        "some-text",
			ContentType: protobuf.ChatMessage_BRIDGE_MESSAGE,
			ChatId:      testPublicChatID,
			Payload: &protobuf.ChatMessage_BridgeMessage{
				BridgeMessage: bridgeMessage,
			},
		},
	}})
}

func messageResponseTo(p *sqlitePersistence, messageID string) (string, error) {
	var responseTo string
	err := p.db.QueryRow("SELECT response_to FROM user_messages WHERE id = ?", messageID).Scan(&responseTo)
	return responseTo, err
}

func TestBridgeMessageReplies(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)

	require.NoError(t, err)

	err = insertMinimalBridgeMessage(p, "message1", "discordId1", "")
	require.NoError(t, err)

	err = insertMinimalBridgeMessage(p, "message2", "discordId2", "message1")
	require.NoError(t, err)

	// "message3 is not delivered yet"

	// this is a reply to a message which was not delivered yet
	err = insertMinimalBridgeMessage(p, "message4", "discordId4", "message3")
	require.NoError(t, err)

	// status message "message2" should have reply_to ="message1" because it's a discord message to another discord message
	responseTo, err := messageResponseTo(p, "message2")
	require.NoError(t, err)
	require.Equal(t, "message1", responseTo)

	responseTo, err = messageResponseTo(p, "message1")
	require.NoError(t, err)
	require.Equal(t, "", responseTo)

	responseTo, err = messageResponseTo(p, "message4")
	require.NoError(t, err)
	require.Equal(t, "message3", responseTo)

	// receiving message for which "message4" is replied to
	err = insertMinimalBridgeMessage(p, "message3", "discordId3", "")
	require.NoError(t, err)

	responseTo, err = messageResponseTo(p, "message3")
	require.NoError(t, err)
	require.Equal(t, "", responseTo)

	// message4 is still replied to message3
	responseTo, err = messageResponseTo(p, "message4")
	require.NoError(t, err)
	require.Equal(t, "message3", responseTo)
}

func createAndSaveMessage(p *sqlitePersistence, id string, from string, deleted bool, communityID string) error {
	return p.SaveMessages([]*common.Message{{
		ID:          id,
		From:        from,
		LocalChatID: testPublicChatID,
		CommunityID: communityID,
		ChatMessage: &protobuf.ChatMessage{
			Timestamp: uint64(time.Now().Unix()),
			Text:      "some-text",
			ChatId:    testPublicChatID,
		},
		Deleted: deleted,
	}})
}

func TestDeleteCommunityMemberMessagesScoped(t *testing.T) {
	for _, test := range []struct {
		name      string
		requested []*protobuf.DeleteCommunityMemberMessage
		want      []string
		wantError bool
		rollback  bool
	}{
		{name: "one", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-a"}}, want: []string{"a"}},
		{name: "all", want: []string{"a", "b"}},
		{name: "multiple channels", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-a"}, {Id: "b", ChatId: "channel-b"}}, want: []string{"a", "b"}},
		{name: "missing", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "absent", ChatId: "channel-a"}}},
		{name: "duplicate and missing", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-a"}, {Id: "absent", ChatId: "channel-a"}, {Id: "a", ChatId: "channel-a"}}, want: []string{"a"}},
		{name: "wrong chat", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-b"}}, wantError: true},
		{name: "contradictory duplicate", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-a"}, {Id: "a", ChatId: "channel-b"}}, wantError: true},
		{name: "wrong author", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "c", ChatId: "channel-a"}}, wantError: true},
		{name: "other community", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "d", ChatId: "external"}}, wantError: true},
		{name: "private chat", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "e", ChatId: "private"}}, wantError: true},
		{name: "forged chat", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "d", ChatId: "channel-a"}}, wantError: true},
		{name: "mixed batch", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-a"}, {Id: "d", ChatId: "external"}}, want: []string{"a"}},
		{name: "post and reply", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-a"}, {Id: "reply", ChatId: "channel-a"}}, want: []string{"a", "reply"}},
		{name: "rollback", requested: []*protobuf.DeleteCommunityMemberMessage{{Id: "a", ChatId: "channel-a"}, {Id: "b", ChatId: "channel-b"}}, wantError: true, rollback: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, err := openTestDB()
			require.NoError(t, err)
			defer db.Close()
			p := newSQLitePersistence(db)
			require.NoError(t, p.SaveChats([]*Chat{
				{ID: "channel-a", CommunityID: "community"},
				{ID: "channel-b", CommunityID: "community"},
				{ID: "external", CommunityID: "other-community"},
				{ID: "private"},
			}))
			for _, message := range []struct{ id, chat, author string }{
				{"a", "channel-a", testPK},
				{"b", "channel-b", testPK},
				{"c", "channel-a", "other-author"},
				{"d", "external", testPK},
				{"e", "private", testPK},
			} {
				require.NoError(t, p.SaveMessages([]*common.Message{{
					ID: message.id, LocalChatID: message.chat, From: message.author,
					// A message's community field must not override its actual chat.
					CommunityID: "community",
					ChatMessage: &protobuf.ChatMessage{ChatId: message.chat, Text: message.id},
				}}))
				_, err = p.SavePinMessage(&common.PinMessage{
					ID: "pin-" + message.id, LocalChatID: message.chat,
					PinMessage: &protobuf.PinMessage{MessageId: message.id, ChatId: message.chat, Pinned: true},
				})
				require.NoError(t, err)
			}
			require.NoError(t, p.SaveMessages([]*common.Message{{
				ID: "wrong-local-chat", LocalChatID: "external", From: testPK,
				ChatMessage: &protobuf.ChatMessage{ChatId: "channel-a", Text: "wrong-local-chat"},
			}}))
			_, err = db.Exec(`UPDATE user_messages SET local_chat_id = ? WHERE id = ?`, "external", "wrong-local-chat")
			require.NoError(t, err)
			require.NoError(t, p.SaveMessages([]*common.Message{{
				ID: "reply", LocalChatID: "channel-a", From: "other-author",
				ChatMessage: &protobuf.ChatMessage{ChatId: "channel-a", ResponseTo: "a", Text: "reply"},
			}}))
			_, err = p.SavePinMessage(&common.PinMessage{
				ID: "pin-a-channel-b", LocalChatID: "channel-b",
				PinMessage: &protobuf.PinMessage{MessageId: "a", ChatId: "channel-b", Pinned: true},
			})
			require.NoError(t, err)
			if test.name == "post and reply" {
				_, err = db.Exec(`UPDATE user_messages SET source = ? WHERE id = ?`, testPK, "reply")
				require.NoError(t, err)
			}
			if test.rollback {
				_, err = db.Exec(`CREATE TRIGGER reject_delete BEFORE DELETE ON user_messages
					WHEN OLD.id = 'b' BEGIN SELECT RAISE(ABORT, 'delete failed'); END`)
				require.NoError(t, err)
			}
			if test.name == "all" {
				selected, err := p.GetCommunityMemberMessagesToDelete(testPK, "community")
				require.NoError(t, err)
				selectedIDs := make([]string, 0, len(selected))
				for _, message := range selected {
					selectedIDs = append(selectedIDs, message.Id)
				}
				require.ElementsMatch(t, test.want, selectedIDs)
			}

			deleted, replies, err := p.deleteCommunityMemberMessages(testPK, "community", test.requested, nil)
			if test.wantError {
				require.Error(t, err)
				if !test.rollback {
					require.ErrorIs(t, err, ErrCommunityMessageScopeMismatch)
				}
				require.Empty(t, deleted)
				require.Empty(t, replies)
			} else {
				require.NoError(t, err)
			}
			var deletedIDs []string
			for _, message := range deleted {
				deletedIDs = append(deletedIDs, message.Id)
				require.Contains(t, []string{"channel-a", "channel-b"}, message.ChatId)
			}
			require.ElementsMatch(t, test.want, deletedIDs)
			for _, id := range []string{"a", "b", "c", "d", "e", "reply", "wrong-local-chat"} {
				var messages, pins int
				require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM user_messages WHERE id = ?", id).Scan(&messages))
				chatID := map[string]string{
					"a": "channel-a", "b": "channel-b", "c": "channel-a",
					"d": "external", "e": "private",
				}[id]
				if chatID == "" {
					pins = 0
				} else {
					require.NoError(t, db.QueryRow(
						"SELECT COUNT(*) FROM pin_messages WHERE message_id = ? AND local_chat_id = ?",
						id, chatID,
					).Scan(&pins))
				}
				if slices.Contains(test.want, id) {
					require.Zero(t, messages, id)
					require.Zero(t, pins, id)
				} else {
					require.Equal(t, 1, messages, id)
					if id != "reply" && id != "wrong-local-chat" {
						require.Equal(t, 1, pins, id)
					}
				}
			}
			if slices.Contains(test.want, "a") &&
				!slices.Contains(test.want, "reply") {
				require.Len(t, replies, 1)
				require.Equal(t, "reply", replies[0].ID)
				require.NotNil(t, replies[0].QuotedMessage)
				require.Equal(t, "a", replies[0].QuotedMessage.ID)
			} else if slices.Contains(test.want, "reply") {
				require.Empty(t, replies)
			}
			var crossChatPins int
			require.NoError(t, db.QueryRow(
				"SELECT COUNT(*) FROM pin_messages WHERE message_id = ? AND local_chat_id = ?",
				"a", "channel-b",
			).Scan(&crossChatPins))
			if slices.Contains(test.want, "a") {
				require.Zero(t, crossChatPins)
			} else {
				require.Equal(t, 1, crossChatPins)
			}
			if !test.wantError {
				repeated, _, err := p.deleteCommunityMemberMessages(testPK, "community", test.requested, nil)
				require.NoError(t, err)
				require.Empty(t, repeated)
			}
		})
	}
}

func TestCommunityMemberDeleteAllClockRollsBack(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()
	p := newSQLitePersistence(db)
	chat := &Chat{ID: testPublicChatID, CommunityID: "community"}
	require.NoError(t, p.SaveChats([]*Chat{chat}))
	require.NoError(t, createAndSaveMessage(p, "target", testPK, false, chat.CommunityID))
	_, err = db.Exec(`CREATE TRIGGER reject_delete BEFORE DELETE ON user_messages
		BEGIN SELECT RAISE(ABORT, 'delete failed'); END`)
	require.NoError(t, err)

	clock := &communityMemberDeleteAllClock{value: 10}
	_, _, err = p.deleteCommunityMemberMessages(testPK, chat.CommunityID, nil, clock)
	require.ErrorContains(t, err, "delete failed")
	_, err = p.MessageByID("target")
	require.NoError(t, err)

	_, err = db.Exec(`DROP TRIGGER reject_delete`)
	require.NoError(t, err)
	deleted, _, err := p.deleteCommunityMemberMessages(testPK, chat.CommunityID, nil, clock)
	require.NoError(t, err)
	require.Len(t, deleted, 1)

	localClock := &communityMemberDeleteAllClock{value: 10, outgoing: true}
	_, _, err = p.deleteCommunityMemberMessages(testPK, chat.CommunityID, nil, localClock)
	require.NoError(t, err)
	require.EqualValues(t, 11, localClock.value)
}

func TestGetCommunityMemberMessagesID(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	testCommunity := "test-community"

	chat := &Chat{
		ID:          testPublicChatID,
		CommunityID: testCommunity,
	}

	err = p.SaveChats([]*Chat{chat})
	require.NoError(t, err)

	messages, err := p.GetCommunityMemberMessagesToDelete(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 0)

	require.NoError(t, createAndSaveMessage(p, "1", testPK, false, testCommunity))

	messages, err = p.GetCommunityMemberMessagesToDelete(testPK, "wrong community")
	require.NoError(t, err)
	require.Len(t, messages, 0)

	messages, err = p.GetCommunityMemberMessagesToDelete("wrong user name", testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 0)

	messages, err = p.GetCommunityMemberMessagesToDelete(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Exactly(t, "1", messages[0].Id)
	require.Exactly(t, testPublicChatID, messages[0].ChatId)

	require.NoError(t, createAndSaveMessage(p, "2", "another user", false, testCommunity))

	messages, err = p.GetCommunityMemberMessagesToDelete(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 1)

	require.NoError(t, createAndSaveMessage(p, "3", testPK, true, testCommunity))

	messages, err = p.GetCommunityMemberMessagesToDelete(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 2)
}

func TestGetCommunityMemberMessages(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	testCommunity := "test-community"

	chat := &Chat{
		ID:          testPublicChatID,
		CommunityID: testCommunity,
	}

	err = p.SaveChats([]*Chat{chat})
	require.NoError(t, err)

	messages, err := p.GetCommunityMemberAllMessages(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 0)

	require.NoError(t, createAndSaveMessage(p, "1", testPK, false, testCommunity))

	messages, err = p.GetCommunityMemberAllMessages(testPK, "wrong community")
	require.NoError(t, err)
	require.Len(t, messages, 0)

	messages, err = p.GetCommunityMemberAllMessages("wrong user name", testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 0)

	messages, err = p.GetCommunityMemberAllMessages(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Exactly(t, "1", messages[0].ID)

	require.NoError(t, createAndSaveMessage(p, "2", "another user", false, testCommunity))

	messages, err = p.GetCommunityMemberAllMessages(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 1)

	require.NoError(t, createAndSaveMessage(p, "3", testPK, true, testCommunity))

	messages, err = p.GetCommunityMemberAllMessages(testPK, testCommunity)
	require.NoError(t, err)
	require.Len(t, messages, 2)
}

func TestPaymentRequestMessages(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	p := newSQLitePersistence(db)
	chatID := testPublicChatID
	var messages []*common.Message

	message := common.Message{
		ID:          strconv.Itoa(1),
		LocalChatID: chatID,
		ChatMessage: &protobuf.ChatMessage{
			Clock: uint64(1),
		},
		From: testPK,
	}
	message.PaymentRequests = []*protobuf.PaymentRequest{
		{
			Amount:   "1.123",
			Symbol:   "ETH",
			Receiver: "0x123",
			ChainId:  1,
			TokenKey: "1-0x0000000000000000000000000000000000000000",
			LogoUri:  "https://example.com/eth-logo.png",
		},
		{
			Amount:   "1.124",
			Symbol:   "DAI",
			Receiver: "0x124",
			ChainId:  11,
			TokenKey: "11-0x0000000000000000000000000000000000000001",
			LogoUri:  "https://example.com/dai-logo.png",
		},
	}

	messages = append(messages, &message)

	err = p.SaveMessages(messages)
	require.NoError(t, err)

	m, _, err := p.MessageByChatID(testPublicChatID, "", "", 10, false)
	require.NoError(t, err)
	require.Len(t, m, 1)

	require.Equal(t, m[0].PaymentRequests, message.PaymentRequests)
}
