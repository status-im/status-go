package protocol

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/connection"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/pkg/messaging"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

type recordingEnvelopeHandler struct {
	messagingtypes.EnvelopeEventsHandler
	mu            sync.Mutex
	sent, expired map[string]int
}

func (h *recordingEnvelopeHandler) record(counts map[string]int, ids [][]byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		counts[cryptotypes.EncodeHex(id)]++
	}
}

func (h *recordingEnvelopeHandler) EnvelopeSent(ids [][]byte)             { h.record(h.sent, ids) }
func (h *recordingEnvelopeHandler) EnvelopeExpired(ids [][]byte, _ error) { h.record(h.expired, ids) }

func (h *recordingEnvelopeHandler) expiredCount(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.expired[id]
}

func (h *recordingEnvelopeHandler) sentCount(id string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sent[id]
}

type failedMessagesEnv struct {
	t        *testing.T
	handler  *recordingEnvelopeHandler
	sender   *Messenger
	receiver *Messenger
	chatID   string
}

func forEachReliableChat(t *testing.T, run func(e *failedMessagesEnv)) {
	for _, group := range []bool{false, true} {
		name := "one to one"
		if group {
			name = "group"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env, err := messaging.NewTestMessagingEnvironment()
			require.NoError(t, err)
			require.NoError(t, env.Setup(t))
			handler := &recordingEnvelopeHandler{sent: map[string]int{}, expired: map[string]int{}}
			sender, err := newRunningTestMessenger(t, env, testMessengerConfig{extraOptions: []Option{
				WithEnvelopeEventsConfig(&messagingtypes.EnvelopeEventsConfig{EnvelopeEventsHandler: handler}),
			}})
			require.NoError(t, err)
			receiver, err := newRunningTestMessenger(t, env, testMessengerConfig{})
			require.NoError(t, err)
			require.NoError(t, makeMutualContacts(sender, receiver))

			e := &failedMessagesEnv{t: t, handler: handler, sender: sender, receiver: receiver, chatID: receiver.myHexIdentity()}
			if !group {
				_, err := sender.CreateOneToOneChat(&requests.CreateOneToOneChat{ID: cryptotypes.FromHex(e.chatID)})
				require.NoError(t, err)
			} else {
				response, err := sender.CreateGroupChatWithMembers(context.Background(), "group", []string{receiver.myHexIdentity()})
				require.NoError(t, err)
				e.chatID = response.Chats()[0].ID
			}
			run(e)
		})
	}
}

func (e *failedMessagesEnv) send(text string) string {
	message := common.NewMessage()
	message.ChatId = e.chatID
	message.ContentType = protobuf.ChatMessage_TEXT_PLAIN
	message.Text = text
	response, err := e.sender.SendChatMessage(context.Background(), message)
	require.NoError(e.t, err)
	return response.Messages()[0].ID
}

func (e *failedMessagesEnv) edit(id, text string) string {
	before, err := e.sender.RawMessagesIDsByType(protobuf.ApplicationMetadataMessage_EDIT_MESSAGE)
	require.NoError(e.t, err)
	_, err = e.sender.EditMessage(context.Background(), &requests.EditMessage{ID: cryptotypes.FromHex(id), Text: text})
	require.NoError(e.t, err)
	after, err := e.sender.RawMessagesIDsByType(protobuf.ApplicationMetadataMessage_EDIT_MESSAGE)
	require.NoError(e.t, err)
	require.Len(e.t, after, len(before)+1)
	for _, editID := range after {
		found := false
		for _, old := range before {
			found = found || old == editID
		}
		if !found {
			return editID
		}
	}
	return ""
}

func (e *failedMessagesEnv) attempts(id string) uint64 {
	attempts, err := e.sender.messaging.SendAttempts(cryptotypes.FromHex(id))
	require.NoError(e.t, err)
	return attempts
}

func (e *failedMessagesEnv) waitForAttempts(id string, count uint64) {
	require.Eventually(e.t, func() bool { return e.attempts(id) == count }, 15*time.Second, 20*time.Millisecond, "attempt %d", count)
}

// secondAttempt makes the first retry due in ~5 s instead of ~72 s.
func (e *failedMessagesEnv) secondAttempt(id string) {
	e.sender.messaging.ConnectionChanged(connection.State{Offline: true})
	e.sender.messaging.ConnectionChanged(connection.State{})
	e.waitForAttempts(id, 2)
}

func (e *failedMessagesEnv) status(id string) string {
	message, err := e.sender.MessageByID(id)
	require.NoError(e.t, err)
	return message.OutgoingStatus
}

// published reports a successful publish. The test node has no peers, so its own
// attempts always fail.
func (e *failedMessagesEnv) published(id string) {
	EnvelopeEventsInterceptor{EnvelopeEventsHandler: e.handler, Messenger: e.sender}.EnvelopeSent([][]byte{cryptotypes.FromHex(id)})
}

func (e *failedMessagesEnv) firstAttempt(id string) {
	e.waitForAttempts(id, 1)
	time.Sleep(500 * time.Millisecond) // for its failure to be handled
}

func (e *failedMessagesEnv) requireReportedAsFailed(id string) {
	require.Eventually(e.t, func() bool {
		return e.status(id) == common.OutgoingStatusExpired && e.handler.expiredCount(id) > 0
	}, 5*time.Second, 20*time.Millisecond)
}

func TestMessageFailsAfterSecondAttempt(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.firstAttempt(id)
		require.Equal(e.t, common.OutgoingStatusSending, e.status(id))
		require.Zero(e.t, e.handler.expiredCount(id), "one failed attempt is no failure yet")

		e.secondAttempt(id)
		e.requireReportedAsFailed(id)

		// Resending restarts the backoff, so its first attempt is no failure either.
		reported := e.handler.expiredCount(id)
		require.NoError(e.t, e.sender.ReSendChatMessage(context.Background(), id))
		e.firstAttempt(id)
		require.Equal(e.t, common.OutgoingStatusSending, e.status(id))
		require.Equal(e.t, reported, e.handler.expiredCount(id))

		e.published(id)
		require.Equal(e.t, common.OutgoingStatusSent, e.status(id))
	})
}

// The automatic retries go on after a failure, and a message that left the
// device once doesn't fail again.
func TestFailedMessageRecoversOnAutomaticRetry(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.firstAttempt(id)
		e.secondAttempt(id)
		e.requireReportedAsFailed(id)

		e.published(id)
		require.Equal(e.t, common.OutgoingStatusSent, e.status(id))
		require.Equal(e.t, 1, e.handler.sentCount(id))

		require.Empty(e.t, e.sender.markFailedMessages([][]byte{cryptotypes.FromHex(id)}))
		require.Equal(e.t, common.OutgoingStatusSent, e.status(id))
	})
}

// A failed edit shows on the message it edits, even when that one was
// delivered, and a resend sends the edit, not the original text.
func TestFailedEditMarksMessageAndIsResent(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.published(id)
		require.Eventually(e.t, func() bool {
			_, err := e.receiver.RetrieveAll()
			require.NoError(e.t, err)
			_, err = e.sender.RetrieveAll()
			require.NoError(e.t, err)
			return e.status(id) == common.OutgoingStatusDelivered
		}, 15*time.Second, 100*time.Millisecond)

		editID := e.edit(id, "edited")
		e.firstAttempt(editID)
		require.Equal(e.t, common.OutgoingStatusDelivered, e.status(id))

		e.secondAttempt(editID)
		e.requireReportedAsFailed(id)
		require.Zero(e.t, e.handler.expiredCount(editID))

		require.NoError(e.t, e.sender.ReSendChatMessage(context.Background(), id))
		e.firstAttempt(editID)
		require.Zero(e.t, e.attempts(id), "the original text is not sent again")
		require.Equal(e.t, common.OutgoingStatusSending, e.status(id))

		e.published(editID)
		require.Equal(e.t, common.OutgoingStatusDelivered, e.status(id))
	})
}
