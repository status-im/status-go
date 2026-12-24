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
	"github.com/status-im/status-go/pkg/messaging/events"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
	"github.com/status-im/status-go/pkg/pubsub"
)

type recordingEnvelopeHandler struct {
	messagingtypes.EnvelopeEventsHandler
	mu            sync.Mutex
	sent, expired map[string]int
	last          map[string]string
	onExpired     map[string]func() // run once, before that message's failure is recorded
}

func (h *recordingEnvelopeHandler) record(counts map[string]int, status string, ids [][]byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, id := range ids {
		counts[cryptotypes.EncodeHex(id)]++
		h.last[cryptotypes.EncodeHex(id)] = status
	}
}

func (h *recordingEnvelopeHandler) EnvelopeSent(ids [][]byte) {
	h.record(h.sent, common.OutgoingStatusSent, ids)
}

func (h *recordingEnvelopeHandler) EnvelopeExpired(ids [][]byte, _ error) {
	for _, id := range ids {
		h.mu.Lock()
		hook := h.onExpired[cryptotypes.EncodeHex(id)]
		delete(h.onExpired, cryptotypes.EncodeHex(id))
		h.mu.Unlock()
		if hook != nil {
			hook()
		}
	}
	h.record(h.expired, common.OutgoingStatusExpired, ids)
}

func (h *recordingEnvelopeHandler) setOnExpired(id string, hook func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onExpired[id] = hook
}

func (h *recordingEnvelopeHandler) lastStatus(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last[id]
}

type recordingSignalsHandler struct {
	MessengerSignalsHandlerMock
	envelopes *recordingEnvelopeHandler
}

func (h *recordingSignalsHandler) MessageDelivered(_, id string) {
	h.envelopes.mu.Lock()
	defer h.envelopes.mu.Unlock()
	h.envelopes.last[id] = common.OutgoingStatusDelivered
}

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
	forEachReliableChatWithNode(t, nil, func(e *failedMessagesEnv, _ *messaging.TestMessagingEnvironment) { run(e) })
}

// forEachReliableChatWithNode starts the messengers with the given state of their node.
func forEachReliableChatWithNode(t *testing.T, state *wakutypes.ConnectionState, run func(e *failedMessagesEnv, env *messaging.TestMessagingEnvironment)) {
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
			env.ReportSendsAsFailed()
			if state != nil {
				env.SetConnectionState(*state)
			}
			handler := &recordingEnvelopeHandler{sent: map[string]int{}, expired: map[string]int{}, last: map[string]string{}, onExpired: map[string]func(){}}
			sender, err := newRunningTestMessenger(t, env, testMessengerConfig{extraOptions: []Option{
				WithEnvelopeEventsConfig(&messagingtypes.EnvelopeEventsConfig{EnvelopeEventsHandler: handler}),
				WithSignalsHandler(&recordingSignalsHandler{envelopes: handler}),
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
			run(e, env)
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
	attempts, _, err := e.sender.messaging.SendAttempts(cryptotypes.FromHex(id))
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

// published reports a successful publish. The node's own reports are all failures.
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

func (e *failedMessagesEnv) retrieveUntil(done func() bool) {
	require.Eventually(e.t, func() bool {
		_, err := e.receiver.RetrieveAll()
		require.NoError(e.t, err)
		_, err = e.sender.RetrieveAll()
		require.NoError(e.t, err)
		return done()
	}, 20*time.Second, 100*time.Millisecond)
}

func (e *failedMessagesEnv) deliver(id string) {
	e.published(id)
	e.retrieveUntil(func() bool { return e.status(id) == common.OutgoingStatusDelivered })
}

func (e *failedMessagesEnv) failEdit(id, text string) string {
	editID := e.edit(id, text)
	e.firstAttempt(editID)
	e.secondAttempt(editID)
	e.requireReportedAsFailed(id)
	return editID
}

// loseQueued drops a message from the retry queue, as when its retries ran out
// or it could not be queued.
func (e *failedMessagesEnv) loseQueued(id string) {
	_, err := e.sender.persistence.db.Exec(`DELETE FROM mvds_states WHERE message_id IN
		(SELECT datasync_id FROM raw_message_confirmations WHERE message_id = ?)`, cryptotypes.FromHex(id))
	require.NoError(e.t, err)
}

func (e *failedMessagesEnv) fail(id string) [][]byte {
	e.sender.messageStatusMu.Lock()
	defer e.sender.messageStatusMu.Unlock()
	return e.sender.markFailedMessages([][]byte{cryptotypes.FromHex(id)})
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

		require.Empty(e.t, e.fail(id))
		require.Equal(e.t, common.OutgoingStatusSent, e.status(id))
	})
}

// A failed edit shows on the message it edits, even when that one was
// delivered, and a resend sends the edit, not the original text.
func TestFailedEditMarksMessageAndIsResent(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.deliver(id)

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

// A confirmation is enough to clear a failed edit, without a successful publish.
func TestConfirmedEditIsNotFailed(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.deliver(id)
		editID := e.failEdit(id, "edited")

		e.retrieveUntil(func() bool {
			raw, err := e.sender.RawMessageByID(editID)
			require.NoError(e.t, err)
			return raw.Sent
		})
		require.Equal(e.t, common.OutgoingStatusDelivered, e.status(id))
	})
}

func TestOnlyTheLatestEditCanFailTheMessage(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.deliver(id)
		first := e.failEdit(id, "first")
		second := e.edit(id, "second")
		e.firstAttempt(second)

		e.published(first)
		require.Equal(e.t, common.OutgoingStatusExpired, e.status(id), "the latest edit still has to be sent")

		require.NoError(e.t, e.sender.UpdateRawMessageSent(first, false))
		e.published(second)
		require.Equal(e.t, common.OutgoingStatusDelivered, e.status(id))
		require.Empty(e.t, e.fail(first))
		require.Equal(e.t, common.OutgoingStatusDelivered, e.status(id))
	})
}

func TestProgressOfTheMessageKeepsItsFailedEdit(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.firstAttempt(id)
		editID := e.failEdit(id, "edited")

		e.published(editID)
		require.Equal(e.t, common.OutgoingStatusExpired, e.status(id), "the message itself still has to be sent")
		require.NoError(e.t, e.sender.UpdateRawMessageSent(editID, false))

		e.published(id)
		require.Equal(e.t, common.OutgoingStatusExpired, e.status(id))
		require.Zero(e.t, e.handler.sentCount(id))
		e.sender.markDeliveredMessageIDs([]string{id})
		require.Equal(e.t, common.OutgoingStatusExpired, e.status(id))

		e.published(editID)
		require.NotEqual(e.t, common.OutgoingStatusExpired, e.status(id))
		require.Equal(e.t, 1, e.handler.sentCount(id))
	})
}

// Nothing retries a message that isn't queued, so its first failure counts, and
// a resend queues it again under the same ID.
func TestUnqueuedMessageFailsAtOnce(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.firstAttempt(id)
		e.loseQueued(id)
		require.Len(e.t, e.fail(id), 1)
		require.Equal(e.t, common.OutgoingStatusExpired, e.status(id))
		require.NoError(e.t, e.sender.ReSendChatMessage(context.Background(), id))
		e.waitForAttempts(id, 1)
		e.published(id)

		editID := e.edit(id, "edited")
		e.firstAttempt(editID)
		e.loseQueued(editID)
		require.Len(e.t, e.fail(editID), 1)
		require.NoError(e.t, e.sender.ReSendChatMessage(context.Background(), id))
		e.waitForAttempts(editID, 1)
	})
}

// A send that never reaches the transport is reported by an event.
func TestFailedMessageEventIsReported(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.firstAttempt(id)
		e.loseQueued(id)
		before := e.handler.expiredCount(id)
		pubsub.Publish(e.sender.messaging.Publisher(), events.FailedMessage{MessageIDs: [][]byte{cryptotypes.FromHex(id)}})
		require.Eventually(e.t, func() bool { return e.handler.expiredCount(id) > before }, 5*time.Second, 20*time.Millisecond)
	})
}

func TestMessagesAreHeldFromStartupUntilTheNodeHasPeers(t *testing.T) {
	disconnected := wakutypes.ConnectionStateDisconnected
	forEachReliableChatWithNode(t, &disconnected, func(e *failedMessagesEnv, env *messaging.TestMessagingEnvironment) {
		id := e.send("hello")
		time.Sleep(2500 * time.Millisecond)
		require.Zero(e.t, e.attempts(id))

		env.ReportConnectionState(wakutypes.ConnectionStateConnected)
		e.waitForAttempts(id, 1)
	})
}

// Messages without automatic retries fail at once, unless they were delivered.
func TestMessageWithoutRetriesFailsUnlessDelivered(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		raw, err := e.sender.RawMessageByID(id)
		require.NoError(e.t, err)
		raw.ResendType = common.ResendTypeRawMessage
		_, err = e.sender.AddRawMessageToWatch(raw)
		require.NoError(e.t, err)
		require.Len(e.t, e.fail(id), 1)

		e.sender.markDeliveredMessageIDs([]string{id})
		require.Empty(e.t, e.fail(id))
	})
}

// The message can be sent or confirmed at the moment its edit fails.
func TestFailedEditIsKeptWhenTheMessageProgressesAtTheSameTime(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		id := e.send("hello")
		e.firstAttempt(id)
		e.published(id)
		editID := e.failEdit(id, "edited")

		for name, progress := range map[string]func(){
			"delivered": func() { e.sender.markDeliveredMessageIDs([]string{id}) },
			"sent":      func() { e.published(id) },
		} {
			for range 300 {
				_, err := e.sender.persistence.db.Exec(`UPDATE user_messages SET outgoing_status = ? WHERE id = ?`, common.OutgoingStatusSent, id)
				require.NoError(e.t, err)
				done := make(chan struct{})
				go func() {
					defer close(done)
					progress()
				}()
				e.fail(editID)
				<-done
				require.Equal(e.t, common.OutgoingStatusExpired, e.status(id), name)
			}
		}
	})
}

// A retry can succeed right after the failure is stored. The failure must not be
// reported after that success: the client would show the message as failed.
func TestFailureIsReportedBeforeTheRecovery(t *testing.T) {
	forEachReliableChat(t, func(e *failedMessagesEnv) {
		recoverDuringReport := func(id string, fail, recover func()) {
			done := make(chan struct{})
			e.handler.setOnExpired(id, func() {
				go func() {
					defer close(done)
					recover()
				}()
				select {
				case <-done:
				case <-time.After(500 * time.Millisecond):
				}
			})
			fail()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				require.Fail(e.t, "the message did not recover")
			}
		}
		requireLast := func(id, status string) {
			require.Equal(e.t, status, e.status(id))
			require.Eventually(e.t, func() bool { return e.handler.expiredCount(id) > 0 }, 5*time.Second, 20*time.Millisecond)
			require.Equal(e.t, status, e.handler.lastStatus(id))
		}

		sent := e.send("fails in the transport")
		e.firstAttempt(sent)
		recoverDuringReport(sent, func() { e.secondAttempt(sent) }, func() { e.published(sent) })
		requireLast(sent, common.OutgoingStatusSent)

		confirmed := e.send("fails before the transport")
		e.firstAttempt(confirmed)
		e.loseQueued(confirmed)
		recoverDuringReport(confirmed, func() {
			pubsub.Publish(e.sender.messaging.Publisher(), events.FailedMessage{MessageIDs: [][]byte{cryptotypes.FromHex(confirmed)}})
		}, func() { e.sender.markDeliveredMessageIDs([]string{confirmed}) })
		requireLast(confirmed, common.OutgoingStatusDelivered)
	})
}
