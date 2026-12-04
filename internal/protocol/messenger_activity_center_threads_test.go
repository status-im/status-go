package protocol

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
)

// Exercise receipt and reload using two independent test identities.
func (s *MessengerActivityCenterMessageSuite) TestThreadMentionAndReplyNotifications() {
	for _, scope := range []string{"group", "community"} {
		s.Run(scope, func() {
			receiver := s.m
			sender := s.newMessenger(bobPassword, []string{bobAddress})
			receiver.featureFlags.Threads = true
			sender.featureFlags.Threads = true

			var chat *Chat
			if scope == "community" {
				community, channel := s.createCommunity(sender)
				chat = channel
				s.advertiseCommunityTo(community, sender, receiver)
				s.joinCommunity(community, sender, receiver)
			} else {
				s.Require().NoError(makeMutualContact(sender, receiver.IdentityPublicKey()))
				s.Require().NoError(makeMutualContact(receiver, sender.IdentityPublicKey()))
				response, err := sender.CreateGroupChatWithMembers(context.Background(), "Activity thread test", []string{receiver.myHexIdentity()})
				s.Require().NoError(err)
				chat = response.Chats()[0]
				_, err = WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
					for _, c := range r.Chats() {
						if c.ID == chat.ID && c.Active {
							return true
						}
					}
					return false
				}, "group invitation not received")
				s.Require().NoError(err)
			}

			root := buildTestMessage(*chat)
			root.Text = "Release planning"
			response, err := receiver.SendChatMessage(context.Background(), root)
			s.Require().NoError(err)
			rootID := response.Messages()[0].ID
			_, err = WaitOnMessengerResponse(sender, func(r *MessengerResponse) bool {
				for _, message := range r.Messages() {
					if message.ID == rootID {
						return true
					}
				}
				return false
			}, "thread root not received")
			s.Require().NoError(err)
			_, err = sender.CreateThread(chat.ID, rootID)
			s.Require().NoError(err)

			for _, kind := range []ActivityCenterType{ActivityCenterNotificationTypeMention, ActivityCenterNotificationTypeReply} {
				message := buildTestMessage(*chat)
				message.Text = "Thread reply"
				message.ThreadId = &rootID
				message.ResponseTo = rootID
				if kind == ActivityCenterNotificationTypeMention {
					message.Text = "Hello @" + receiver.myHexIdentity()
				}
				_, err = sender.SendChatMessage(context.Background(), message)
				s.Require().NoError(err)
				received, err := WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
					for _, notification := range r.ActivityCenterNotifications() {
						if notification.Message != nil && notification.Message.ID == message.ID {
							return true
						}
					}
					return false
				}, "thread notification not received")
				s.Require().NoError(err)
				var notification *ActivityCenterNotification
				for _, n := range received.ActivityCenterNotifications() {
					if n.Message != nil && n.Message.ID == message.ID {
						notification = n
					}
				}
				s.Require().NotNil(notification)
				s.Require().Equal(kind, notification.Type)
				s.Require().Equal(rootID, notification.Message.GetThreadId())
				s.Require().Equal("Release planning", notification.ThreadName)

				individual, err := receiver.ActivityCenterNotification(notification.ID)
				s.Require().NoError(err)
				s.Require().NotNil(individual)
				s.Require().Equal(rootID, individual.Message.GetThreadId())
				s.Require().Equal(notification.ThreadName, individual.ThreadName)

				page, err := receiver.ActivityCenterNotifications(ActivityCenterNotificationsRequest{Limit: 100, ReadType: ActivityCenterQueryParamsReadAll})
				s.Require().NoError(err)
				var reloaded *ActivityCenterNotification
				for _, n := range page.Notifications {
					if n.ID.String() == notification.ID.String() {
						reloaded = n
					}
				}
				s.Require().NotNil(reloaded)
				s.Require().Equal(notification.ThreadName, reloaded.ThreadName)
				ids := []types.HexBytes{notification.ID}
				read, err := receiver.MarkActivityCenterNotificationsRead(context.Background(), ids, 0, false)
				s.Require().NoError(err)
				s.Require().Len(read.ActivityCenterNotifications(), 1)
				s.Require().Equal(notification.ThreadName, read.ActivityCenterNotifications()[0].ThreadName)
				unread, err := receiver.MarkActivityCenterNotificationsUnread(context.Background(), ids, receiver.GetCurrentTimeInMillis()+1, false)
				s.Require().NoError(err)
				s.Require().Len(unread.ActivityCenterNotifications(), 1)
				s.Require().Equal(notification.ThreadName, unread.ActivityCenterNotifications()[0].ThreadName)

				readFromChat, err := receiver.MarkMessagesRead(chat.ID, []string{message.ID})
				s.Require().NoError(err)
				s.Require().Len(readFromChat.ActivityCenterNotifications(), 1)
				s.Require().True(readFromChat.ActivityCenterNotifications()[0].Read)
				s.Require().Equal(notification.ThreadName, readFromChat.ActivityCenterNotifications()[0].ThreadName)

				unreadFromChat, err := receiver.MarkMessageAsUnread(chat.ID, message.ID)
				s.Require().NoError(err)
				var unreadNotification *ActivityCenterNotification
				for _, n := range unreadFromChat.ActivityCenterNotifications() {
					if n.ID.String() == notification.ID.String() {
						unreadNotification = n
					}
				}
				s.Require().NotNil(unreadNotification)
				s.Require().False(unreadNotification.Read)
				s.Require().Equal(notification.ThreadName, unreadNotification.ThreadName)

				_, _, seenFromChat, err := receiver.MarkMessagesSeen(chat.ID, []string{message.ID})
				s.Require().NoError(err)
				s.Require().Len(seenFromChat, 1)
				s.Require().True(seenFromChat[0].Read)
				s.Require().Equal(notification.ThreadName, seenFromChat[0].ThreadName)
			}
		})
	}
}

func (s *MessengerActivityCenterMessageSuite) newThreadStartGroupChat() (*Messenger, *Messenger, *Chat) {
	receiver := s.m
	sender := s.newMessenger(bobPassword, []string{bobAddress})
	receiver.featureFlags.Threads = true
	sender.featureFlags.Threads = true
	s.Require().NoError(makeMutualContact(sender, receiver.IdentityPublicKey()))
	s.Require().NoError(makeMutualContact(receiver, sender.IdentityPublicKey()))
	response, err := sender.CreateGroupChatWithMembers(context.Background(), "Thread start test", []string{receiver.myHexIdentity()})
	s.Require().NoError(err)
	chat := response.Chats()[0]
	_, err = WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
		for _, c := range r.Chats() {
			if c.ID == chat.ID && c.Active {
				return true
			}
		}
		return false
	}, "group invitation not received")
	s.Require().NoError(err)
	return receiver, sender, chat
}

// A first thread message received before the thread's creation metadata waits
// until the creator is known: the parent author is notified only if someone
// else created the thread.
func (s *MessengerActivityCenterMessageSuite) TestThreadStartNotificationWaitsForCreator() {
	receiver, sender, chat := s.newThreadStartGroupChat()
	senderID := sender.myHexIdentity()
	nextMessageID := 0

	receiveBeforeCreation := func(rootText string, mentioned bool) (string, *common.Message) {
		root := buildTestMessage(*chat)
		root.Text = rootText
		response, err := receiver.SendChatMessage(context.Background(), root)
		s.Require().NoError(err)
		rootID := response.Messages()[0].ID

		// Stored as if received before the creation metadata.
		message := buildTestMessage(*chat)
		nextMessageID++
		message.ID = fmt.Sprintf("0x%064x", nextMessageID)
		message.From = senderID
		message.Text = "Thread message"
		message.ThreadId = &rootID
		message.New = true
		message.ThreadMetadataCreationAuthorized = true
		message.Mentioned = mentioned
		s.Require().NoError(receiver.SaveMessages([]*common.Message{message}))
		thread, err := receiver.persistence.ThreadByID(chat.ID, rootID)
		s.Require().NoError(err)
		s.Require().True(thread.CreatorPending)

		state := &ReceivedMessageState{AllChats: receiver.allChats, Response: &MessengerResponse{}}
		s.Require().NoError(state.addNewActivityCenterNotification(receiver.identity.PublicKey, receiver, message, nil))
		if mentioned {
			s.Require().Len(state.Response.ActivityCenterNotifications(), 1)
		} else {
			s.Require().Empty(state.Response.ActivityCenterNotifications())
		}
		return rootID, message
	}
	handleCreation := func(rootID string, signer *ecdsa.PrivateKey) *MessengerResponse {
		clock := receiver.getTimesource().GetCurrentTime()
		state := &ReceivedMessageState{
			AllChats: receiver.allChats,
			Response: &MessengerResponse{},
			CurrentMessageState: &CurrentMessageState{
				PublicKey:        &signer.PublicKey,
				WhisperTimestamp: clock,
			},
		}
		metadata := &protobuf.ThreadMetadata{
			Clock:       clock,
			ChatId:      chat.ID,
			ThreadId:    rootID,
			Name:        "Thread",
			CreatorId:   contacts.ContactIDFromPublicKey(&signer.PublicKey),
			MessageType: protobuf.MessageType_PRIVATE_GROUP,
		}
		s.Require().NoError(receiver.HandleThreadMetadata(context.Background(), state, metadata, nil))
		return state.Response
	}

	s.Run("created by someone else", func() {
		rootID, message := receiveBeforeCreation("Release planning", false)
		notifications := handleCreation(rootID, sender.identity).ActivityCenterNotifications()
		s.Require().Len(notifications, 1)
		s.Require().Equal(ActivityCenterNotificationTypeReply, notifications[0].Type)
		s.Require().Equal(message.ID, notifications[0].Message.ID)
		s.Require().Equal(rootID, notifications[0].ReplyMessage.ID)
		stored, err := receiver.persistence.GetActivityCenterNotificationByID(types.FromHex(message.ID))
		s.Require().NoError(err)
		s.Require().NotNil(stored)
		s.Require().Equal(rootID, stored.ReplyMessage.ID)

		// A retry of the creation metadata does not notify again.
		s.Require().Empty(handleCreation(rootID, sender.identity).ActivityCenterNotifications())
	})

	// Whether the message already notified the user comes from the stored
	// notification, not from the message's current content.
	s.Run("mention removed by an edit", func() {
		rootID, message := receiveBeforeCreation("Budget", true)
		ids := []types.HexBytes{types.FromHex(message.ID)}
		_, err := receiver.MarkActivityCenterNotificationsRead(context.Background(), ids, 0, false)
		s.Require().NoError(err)
		message.Mentioned = false
		s.Require().NoError(receiver.SaveMessages([]*common.Message{message}))
		s.Require().Empty(handleCreation(rootID, sender.identity).ActivityCenterNotifications())
		stored, err := receiver.persistence.GetActivityCenterNotificationByID(ids[0])
		s.Require().NoError(err)
		s.Require().NotNil(stored)
		s.Require().Equal(ActivityCenterNotificationTypeMention, stored.Type)
		s.Require().True(stored.Read)
	})

	s.Run("mention added by an edit", func() {
		rootID, message := receiveBeforeCreation("Offsite", false)
		message.Mentioned = true
		s.Require().NoError(receiver.SaveMessages([]*common.Message{message}))
		notifications := handleCreation(rootID, sender.identity).ActivityCenterNotifications()
		s.Require().Len(notifications, 1)
		s.Require().Equal(ActivityCenterNotificationTypeReply, notifications[0].Type)
		s.Require().Equal(rootID, notifications[0].ReplyMessage.ID)
	})

	s.Run("created by the parent author on another device", func() {
		rootID, message := receiveBeforeCreation("Roadmap", false)
		s.Require().Empty(handleCreation(rootID, receiver.identity).ActivityCenterNotifications())
		thread, err := receiver.persistence.ThreadByID(chat.ID, rootID)
		s.Require().NoError(err)
		s.Require().Equal(receiver.myHexIdentity(), thread.CreatorID)
		stored, err := receiver.persistence.GetActivityCenterNotificationByID(types.FromHex(message.ID))
		s.Require().NoError(err)
		s.Require().Nil(stored)
	})
}

func (s *MessengerActivityCenterMessageSuite) TestThreadStartNotificationWaitsForParent() {
	receiver, sender, chat := s.newThreadStartGroupChat()

	// The author's receiving installation learns about the thread before it
	// receives the author's original message from another installation.
	parent := buildTestMessage(*chat)
	parent.ID = fmt.Sprintf("0x%064x", 1)
	parent.From = receiver.myHexIdentity()
	parent.Clock = 1

	first := buildTestMessage(*chat)
	first.ID = fmt.Sprintf("0x%064x", 2)
	first.From = sender.myHexIdentity()
	first.Clock = 2
	first.ThreadId = &parent.ID
	first.New = true
	first.ThreadMetadataCreationAuthorized = true

	receive := func(message *common.Message) *MessengerResponse {
		state := receiver.buildMessageState()
		state.Response.AddMessage(message)
		response, err := receiver.saveDataAndPrepareResponse(state)
		s.Require().NoError(err)
		return response
	}

	s.Require().Empty(receive(first).ActivityCenterNotifications())

	state := receiver.buildMessageState()
	state.CurrentMessageState = &CurrentMessageState{
		PublicKey: sender.IdentityPublicKey(), WhisperTimestamp: 3,
	}
	metadata := &protobuf.ThreadMetadata{
		Clock:       3,
		ChatId:      chat.ID,
		ThreadId:    parent.ID,
		Name:        "Thread",
		CreatorId:   sender.myHexIdentity(),
		MessageType: protobuf.MessageType_PRIVATE_GROUP,
	}
	s.Require().NoError(receiver.HandleThreadMetadata(context.Background(), state, metadata, nil))
	s.Require().Empty(state.Response.ActivityCenterNotifications())

	notifications := receive(parent).ActivityCenterNotifications()
	s.Require().Len(notifications, 1)
	s.Require().Equal(ActivityCenterNotificationTypeReply, notifications[0].Type)
	s.Require().Equal(first.ID, notifications[0].Message.ID)
	s.Require().Equal(parent.ID, notifications[0].ReplyMessage.ID)

	stored, err := receiver.persistence.GetActivityCenterNotificationByID(types.FromHex(first.ID))
	s.Require().NoError(err)
	s.Require().NotNil(stored)
	s.Require().Equal(parent.ID, stored.ReplyMessage.ID)
	s.Require().Empty(receive(parent).ActivityCenterNotifications())
}

// Someone else starting a thread on the user's message notifies them once,
// without the first thread message quoting the parent.
func (s *MessengerActivityCenterMessageSuite) TestThreadStartNotifiesParentAuthorOnce() {
	receiver, sender, chat := s.newThreadStartGroupChat()

	sendRoot := func(text string) string {
		root := buildTestMessage(*chat)
		root.Text = text
		response, err := receiver.SendChatMessage(context.Background(), root)
		s.Require().NoError(err)
		rootID := response.Messages()[0].ID
		_, err = WaitOnMessengerResponse(sender, func(r *MessengerResponse) bool {
			for _, message := range r.Messages() {
				if message.ID == rootID {
					return true
				}
			}
			return false
		}, "thread root not received")
		s.Require().NoError(err)
		return rootID
	}
	sendInThreadMessage := func(rootID, text string, responseTo ...string) (*common.Message, *ActivityCenterNotification) {
		message := buildTestMessage(*chat)
		message.Text = text
		message.ThreadId = &rootID
		if len(responseTo) > 0 {
			message.ResponseTo = responseTo[0]
		}
		_, err := sender.SendChatMessage(context.Background(), message)
		s.Require().NoError(err)
		received, err := WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
			for _, m := range r.Messages() {
				if m.ID == message.ID {
					return true
				}
			}
			return false
		}, "thread message not received")
		s.Require().NoError(err)
		var notification *ActivityCenterNotification
		for _, n := range received.ActivityCenterNotifications() {
			if n.Message != nil && n.Message.ID == message.ID {
				notification = n
			}
		}
		stored, err := receiver.persistence.GetActivityCenterNotificationByID(types.FromHex(message.ID))
		s.Require().NoError(err)
		s.Require().Equal(notification == nil, stored == nil)
		return message, notification
	}
	sendInThread := func(rootID, text string) *ActivityCenterNotification {
		_, notification := sendInThreadMessage(rootID, text)
		return notification
	}
	parentAuthorNotified := func(rootID string) bool {
		var notified bool
		s.Require().NoError(receiver.persistence.db.QueryRow(
			`SELECT parent_author_notified FROM threads WHERE thread_id = ? AND chat_id = ?`, rootID, chat.ID).Scan(&notified))
		return notified
	}

	s.Run("first message", func() {
		rootID := sendRoot("Release planning")
		_, err := sender.CreateThread(chat.ID, rootID)
		s.Require().NoError(err)
		first := sendInThread(rootID, "Let's discuss here")
		s.Require().NotNil(first)
		s.Require().Equal(ActivityCenterNotificationTypeReply, first.Type)
		s.Require().Empty(first.Message.ResponseTo)
		s.Require().NotNil(first.ReplyMessage)
		s.Require().Equal(rootID, first.ReplyMessage.ID)
		s.Require().Nil(sendInThread(rootID, "Second message"))
	})

	// The edit's reply target must not replace the thread's parent, also when
	// the first message quotes someone else's message.
	for _, quote := range []bool{false, true} {
		s.Run(fmt.Sprintf("editing the first message keeps the parent (quote=%t)", quote), func() {
			var responseTo string
			if quote {
				quoted := buildTestMessage(*chat)
				quoted.Text = "Quoted message"
				response, err := sender.SendChatMessage(context.Background(), quoted)
				s.Require().NoError(err)
				responseTo = response.Messages()[0].ID
				_, err = WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
					for _, m := range r.Messages() {
						if m.ID == responseTo {
							return true
						}
					}
					return false
				}, "quoted message not received")
				s.Require().NoError(err)
			}
			rootID := sendRoot("Hiring")
			_, err := sender.CreateThread(chat.ID, rootID)
			s.Require().NoError(err)
			message, first := sendInThreadMessage(rootID, "Original text", responseTo)
			s.Require().NotNil(first)
			s.Require().Equal(rootID, first.ReplyMessage.ID)
			_, err = sender.EditMessage(context.Background(), &requests.EditMessage{ID: types.FromHex(message.ID), Text: "Edited text"})
			s.Require().NoError(err)
			_, err = WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
				for _, n := range r.ActivityCenterNotifications() {
					if n.Message != nil && n.Message.ID == message.ID && n.Message.Text == "Edited text" {
						return true
					}
				}
				return false
			}, "edited notification not received")
			s.Require().NoError(err)
			stored, err := receiver.persistence.GetActivityCenterNotificationByID(types.FromHex(message.ID))
			s.Require().NoError(err)
			s.Require().NotNil(stored)
			s.Require().Equal("Edited text", stored.Message.Text)
			s.Require().NotNil(stored.ReplyMessage)
			s.Require().Equal(rootID, stored.ReplyMessage.ID)
		})
	}

	s.Run("threads disabled", func() {
		// The thread is known locally, as after restoring a backup.
		rootID := sendRoot("Offsite")
		_, err := sender.CreateThread(chat.ID, rootID)
		s.Require().NoError(err)
		_, err = WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
			for _, thread := range r.Threads() {
				if thread.ThreadID == rootID {
					return true
				}
			}
			return false
		}, "thread metadata not received")
		s.Require().NoError(err)
		receiver.featureFlags.Threads = false
		defer func() { receiver.featureFlags.Threads = true }()
		s.Require().Nil(sendInThread(rootID, "Let's plan"))
		s.Require().False(parentAuthorNotified(rootID))
	})

	s.Run("first message mentions the parent author", func() {
		rootID := sendRoot("Budget")
		_, err := sender.CreateThread(chat.ID, rootID)
		s.Require().NoError(err)
		first := sendInThread(rootID, "Hello @"+receiver.myHexIdentity())
		s.Require().NotNil(first)
		s.Require().Equal(ActivityCenterNotificationTypeMention, first.Type)
		s.Require().Nil(sendInThread(rootID, "Second message"))
	})

	s.Run("thread created by the parent author", func() {
		rootID := sendRoot("Roadmap")
		_, err := receiver.CreateThread(chat.ID, rootID)
		s.Require().NoError(err)
		_, err = WaitOnMessengerResponse(sender, func(r *MessengerResponse) bool {
			for _, thread := range r.Threads() {
				if thread.ThreadID == rootID {
					return true
				}
			}
			return false
		}, "thread metadata not received")
		s.Require().NoError(err)
		s.Require().Nil(sendInThread(rootID, "Joining the thread"))
	})
}

// Only the earliest message from others claims the thread start notification,
// so out-of-order delivery and restored history do not notify again.
func TestClaimThreadStartNotification(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	p := newSQLitePersistence(db)
	require.NoError(t, p.SaveChat(Chat{ID: testPK, ChatType: ChatTypePrivateGroupChat}))
	threadID := "parent"
	message := func(id, from string, clock uint64) *common.Message {
		m := &common.Message{ID: id, LocalChatID: testPK, From: from, ChatMessage: &protobuf.ChatMessage{Clock: clock}}
		if id != threadID {
			m.ThreadId = &threadID
		}
		return m
	}
	later, earlier := message("later", "other", 3), message("earlier", "other", 2)
	require.NoError(t, p.SaveMessages([]*common.Message{message(threadID, "me", 1), message("own", "me", 1), later, earlier}))
	require.NoError(t, p.UpsertThread(threadID, testPK, threadID, "Thread"))
	require.NoError(t, p.SetThreadCreator(threadID, testPK, "other"))

	t.Run("same clock uses the ID tie-breaker", func(t *testing.T) {
		tieThreadID := "tie-parent"
		tieParent := message(tieThreadID, "me", 10)
		tieParent.ThreadId = nil
		lowerID := message("0x01", "other", 11)
		lowerID.ThreadId = &tieThreadID
		higherID := message("0x02", "other", 11)
		higherID.ThreadId = &tieThreadID
		require.NoError(t, p.SaveMessages([]*common.Message{tieParent, higherID, lowerID}))
		require.NoError(t, p.UpsertThread(tieThreadID, testPK, tieThreadID, "Tie"))
		require.NoError(t, p.SetThreadCreator(tieThreadID, testPK, "other"))
		firstID, err := p.EarliestThreadMessageIDFromOthers(testPK, tieThreadID, "me")
		require.NoError(t, err)
		require.Equal(t, lowerID.ID, firstID)
		_, claimed, err := p.ClaimThreadStartNotification(higherID, "me")
		require.NoError(t, err)
		require.False(t, claimed, "the lexically earlier ID is the first message")
		parentID, claimed, err := p.ClaimThreadStartNotification(lowerID, "me")
		require.NoError(t, err)
		require.True(t, claimed)
		require.Equal(t, tieThreadID, parentID)
	})

	t.Run("notification failure rolls back the claim", func(t *testing.T) {
		failureThreadID := "failure-parent"
		failureParent := message(failureThreadID, "me", 20)
		failureParent.ThreadId = nil
		failureMessage := message("failure-reply", "other", 21)
		failureMessage.ID = "0x0000000000000000000000000000000000000000000000000000000000000003"
		failureMessage.ThreadId = &failureThreadID
		require.NoError(t, p.SaveMessages([]*common.Message{failureParent, failureMessage}))
		require.NoError(t, p.UpsertThread(failureThreadID, testPK, failureThreadID, "Failure"))
		require.NoError(t, p.SetThreadCreator(failureThreadID, testPK, "other"))

		invalid := &ActivityCenterNotification{
			ID:        types.FromHex(failureMessage.ID),
			Timestamp: 1,
			Message:   failureMessage,
			ChatID:    testPK,
		}
		claimed, err := p.ClaimThreadStartNotificationAndSave(failureMessage, "me", invalid)
		require.ErrorIs(t, err, ErrInvalidActivityCenterNotification)
		require.False(t, claimed)

		valid := &ActivityCenterNotification{
			ID:        types.FromHex(failureMessage.ID),
			Type:      ActivityCenterNotificationTypeReply,
			Timestamp: 1,
			ChatID:    testPK,
		}
		claimed, err = p.ClaimThreadStartNotificationAndSave(failureMessage, "me", valid)
		require.NoError(t, err)
		require.True(t, claimed, "a failed save must leave the claim available")
		stored, err := p.GetActivityCenterNotificationByID(valid.ID)
		require.NoError(t, err)
		require.NotNil(t, stored)
	})

	_, claimed, err := p.ClaimThreadStartNotification(later, "me")
	require.NoError(t, err)
	require.False(t, claimed, "an earlier message from others exists")
	_, claimed, err = p.ClaimThreadStartNotification(earlier, "other")
	require.NoError(t, err)
	require.False(t, claimed, "the parent belongs to someone else")
	parentMessageID, claimed, err := p.ClaimThreadStartNotification(earlier, "me")
	require.NoError(t, err)
	require.True(t, claimed)
	require.Equal(t, threadID, parentMessageID)
	_, claimed, err = p.ClaimThreadStartNotification(earlier, "me")
	require.NoError(t, err)
	require.False(t, claimed, "already claimed")

	require.NoError(t, p.UpsertThread("created", testPK, threadID, "Own thread"))
	require.NoError(t, p.SetThreadCreator("created", testPK, "me"))
	createdThreadID := "created"
	own := message("in-own", "other", 4)
	own.ThreadId = &createdThreadID
	require.NoError(t, p.SaveMessages([]*common.Message{own}))
	_, claimed, err = p.ClaimThreadStartNotification(own, "me")
	require.NoError(t, err)
	require.False(t, claimed, "the parent author created the thread")

	// Nothing is claimed while the thread's creator is unknown.
	pendingThreadID := "pending"
	pendingParent := message(pendingThreadID, "me", 7)
	pendingParent.ThreadId = nil
	pending := message("in-pending", "other", 8)
	pending.ThreadId = &pendingThreadID
	pending.ThreadMetadataCreationAuthorized = true
	require.NoError(t, p.SaveMessages([]*common.Message{pendingParent, pending}))
	_, claimed, err = p.ClaimThreadStartNotification(pending, "me")
	require.NoError(t, err)
	require.False(t, claimed, "the creator is unknown")
	require.NoError(t, p.SetThreadCreator(pendingThreadID, testPK, "other"))
	_, claimed, err = p.ClaimThreadStartNotification(pending, "me")
	require.NoError(t, err)
	require.True(t, claimed)

	// Restored threads may use a thread ID that differs from their parent's ID.
	restoredThreadID := "restored"
	restoredParent := message("restored-parent", "me", 5)
	restoredParent.ThreadId = nil
	require.NoError(t, p.SaveMessages([]*common.Message{restoredParent}))
	require.NoError(t, p.UpsertThread(restoredThreadID, testPK, "restored-parent", "Restored"))
	restored := message("in-restored", "other", 6)
	restored.ThreadId = &restoredThreadID
	require.NoError(t, p.SaveMessages([]*common.Message{restored}))
	// A restored thread without a known creator may have been created by the user.
	_, claimed, err = p.ClaimThreadStartNotification(restored, "me")
	require.NoError(t, err)
	require.False(t, claimed, "the creator was never recorded")
	require.NoError(t, p.SetThreadCreator(restoredThreadID, testPK, "other"))
	parentMessageID, claimed, err = p.ClaimThreadStartNotification(restored, "me")
	require.NoError(t, err)
	require.True(t, claimed)
	require.Equal(t, "restored-parent", parentMessageID)
}

// Verify thread name resolution respects notification type, chat scope, and the feature flag.
func TestActivityCenterThreadNames(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	p := newSQLitePersistence(db)
	require.NoError(t, p.SaveChat(Chat{ID: testPK, ChatType: ChatTypeOneToOne}))
	require.NoError(t, p.SaveMessages([]*common.Message{{ID: "parent", LocalChatID: testPK, From: "creator", ChatMessage: &protobuf.ChatMessage{Text: "Release planning", Clock: 1}}}))
	require.NoError(t, p.UpsertThread("parent", testPK, "parent", "Release planning"))
	m := &Messenger{persistence: p, logger: zap.NewNop()}
	m.featureFlags.Threads = true
	threadID := "parent"
	message := &common.Message{ChatMessage: &protobuf.ChatMessage{ThreadId: &threadID}}
	mention := &ActivityCenterNotification{ChatID: testPK, Type: ActivityCenterNotificationTypeMention, Message: message}
	reply := &ActivityCenterNotification{ChatID: testPK, Type: ActivityCenterNotificationTypeReply, Message: message}
	unrelated := &ActivityCenterNotification{ChatID: testPK, Type: ActivityCenterNotificationTypeContactRequest, Message: message}
	otherChat := &ActivityCenterNotification{ChatID: "other-chat", Type: ActivityCenterNotificationTypeMention, Message: message}
	mainChat := &ActivityCenterNotification{ChatID: testPK, Type: ActivityCenterNotificationTypeMention,
		Message: &common.Message{ChatMessage: &protobuf.ChatMessage{}}, ReplyMessage: message}
	m.populateActivityCenterThreadNames([]*ActivityCenterNotification{nil, {}, mention, reply, unrelated, otherChat, mainChat})
	require.Equal(t, "Release planning", mention.ThreadName)
	require.Equal(t, "Release planning", reply.ThreadName)
	require.Empty(t, unrelated.ThreadName)
	require.Empty(t, otherChat.ThreadName)
	require.Empty(t, mainChat.ThreadName)

	t.Run("missing thread metadata", func(t *testing.T) {
		missingThreadID := "missing-thread"
		notification := &ActivityCenterNotification{
			ChatID: testPK,
			Type:   ActivityCenterNotificationTypeMention,
			Message: &common.Message{ChatMessage: &protobuf.ChatMessage{
				ThreadId: &missingThreadID,
			}},
		}
		m.populateActivityCenterThreadNames([]*ActivityCenterNotification{notification, reply})
		require.Empty(t, notification.ThreadName)
		require.Equal(t, missingThreadID, notification.Message.GetThreadId())
		require.Equal(t, "Release planning", reply.ThreadName)
		encoded, err := json.Marshal(notification)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), `"threadName"`)
	})

	t.Run("empty thread name", func(t *testing.T) {
		updated, err := p.UpdateThreadMetadata(testPK, threadID, "", 1)
		require.NoError(t, err)
		require.True(t, updated)
		m.populateActivityCenterThreadNames([]*ActivityCenterNotification{mention, reply})
		require.Empty(t, mention.ThreadName)
		require.Empty(t, reply.ThreadName)
		require.Equal(t, threadID, mention.Message.GetThreadId())
	})

	t.Run("renamed thread", func(t *testing.T) {
		updated, err := p.UpdateThreadMetadata(testPK, threadID, "Updated release plan", 2)
		require.NoError(t, err)
		require.True(t, updated)
		m.populateActivityCenterThreadNames([]*ActivityCenterNotification{mention, reply})
		require.Equal(t, "Updated release plan", mention.ThreadName)
		require.Equal(t, "Updated release plan", reply.ThreadName)
	})

	m.featureFlags.Threads = false
	mention.ThreadName = ""
	m.populateActivityCenterThreadNames([]*ActivityCenterNotification{mention})
	require.Empty(t, mention.ThreadName)
	encoded, err := json.Marshal(mention)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), `"threadName"`)
}
