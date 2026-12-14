package protocol

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
)

type MessengerThreadsSuite struct {
	MessengerBaseTestSuite
}

func TestMessengerThreadsSuite(t *testing.T) {
	suite.Run(t, new(MessengerThreadsSuite))
}

func (s *MessengerThreadsSuite) SetupTest() {
	s.MessengerBaseTestSuite.SetupTest()
	// Enable threads feature for tests
	s.m.featureFlags.Threads = true
}

func (s *MessengerThreadsSuite) createJoinedOneToOneThreadChat() *Chat {
	receiver := s.newMessenger()
	receiver.featureFlags.Threads = true

	receiverChat := CreateOneToOneChat("thread-sender", &s.m.identity.PublicKey, receiver.getTimesource())
	s.Require().NoError(receiver.SaveChat(receiverChat))
	_, err := receiver.Join(receiverChat)
	s.Require().NoError(err)

	senderChat := CreateOneToOneChat("thread-receiver", &receiver.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(senderChat))
	_, err = s.m.Join(senderChat)
	s.Require().NoError(err)

	return senderChat
}

func (s *MessengerThreadsSuite) TestCreateThreadRequiresParentMessage() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Attempt to create thread for non-existent parent
	_, err := s.m.CreateThread(chat.ID, "non-existent-parent")
	s.Require().Error(err)
	s.Require().Contains(err.Error(), "parent message not found")
}

func (s *MessengerThreadsSuite) TestSenderCanCreateThreadAllowsCommunityMembersAndRejectsNonMembers() {
	communityResponse, err := s.m.CreateCommunity(&requests.CreateCommunity{
		Membership:  protobuf.CommunityPermissions_AUTO_ACCEPT,
		Name:        "test community",
		Color:       "#ffffff",
		Description: "test community description",
	}, false)
	s.Require().NoError(err)

	community := communityResponse.Communities()[0]
	s.Require().False(community.AllowsAllMembersToCreateThread())
	chatResponse, err := s.m.CreateCommunityChat(community.ID(), &protobuf.CommunityChat{
		Permissions: &protobuf.CommunityPermissions{Access: protobuf.CommunityPermissions_AUTO_ACCEPT},
		Identity:    &protobuf.ChatIdentity{DisplayName: "test chat"},
	})
	s.Require().NoError(err)
	chat := chatResponse.Chats()[0]

	member, err := crypto.GenerateKey()
	s.Require().NoError(err)
	_, err = community.AddMember(&member.PublicKey, nil, community.Clock())
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	s.Require().False(community.IsPrivilegedMember(&member.PublicKey))

	allowed, err := s.m.senderCanCreateThread(chat, &s.m.identity.PublicKey)
	s.Require().NoError(err)
	s.Require().True(allowed)

	allowed, err = s.m.senderCanCreateThread(chat, &member.PublicKey)
	s.Require().NoError(err)
	s.Require().True(allowed)

	nonMember, err := crypto.GenerateKey()
	s.Require().NoError(err)
	allowed, err = s.m.senderCanCreateThread(chat, &nonMember.PublicKey)
	s.Require().NoError(err)
	s.Require().False(allowed)
}

func (s *MessengerThreadsSuite) TestDelayedCommunityThreadCreationPreservesReplyActivity() {
	communityResponse, err := s.m.CreateCommunity(&requests.CreateCommunity{
		Membership: protobuf.CommunityPermissions_AUTO_ACCEPT,
		Name:       "thread activity", Color: "#ffffff", Description: "thread activity",
	}, false)
	s.Require().NoError(err)
	community := communityResponse.Communities()[0]
	chatResponse, err := s.m.CreateCommunityChat(community.ID(), &protobuf.CommunityChat{
		Permissions: &protobuf.CommunityPermissions{Access: protobuf.CommunityPermissions_AUTO_ACCEPT},
		Identity:    &protobuf.ChatIdentity{DisplayName: "thread activity"},
	})
	s.Require().NoError(err)
	chat := chatResponse.Chats()[0]
	member, err := crypto.GenerateKey()
	s.Require().NoError(err)
	allowed, err := s.m.senderCanCreateThread(chat, &member.PublicKey)
	s.Require().NoError(err)
	s.Require().False(allowed)

	now := s.m.getTimesource().GetCurrentTime()
	old := now - uint64(threadInactivityTTL.Milliseconds()) - 1000
	reply := buildTestMessage(*chat)
	reply.ID = "early-member-reply"
	reply.From = contacts.ContactIDFromPublicKey(&member.PublicKey)
	reply.Timestamp = now
	threadID := "delayed-community-thread"
	reply.ChatMessage.ThreadId = &threadID
	reply.ThreadMetadataCreationAuthorized = false
	s.Require().NoError(s.m.SaveMessages([]*common.Message{reply}))
	s.m.touchThreadActivity([]*common.Message{reply}, func(*common.Message) bool { return true })
	_, err = s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().ErrorIs(err, common.ErrRecordNotFound)

	state := &ReceivedMessageState{
		Response: &MessengerResponse{},
		CurrentMessageState: &CurrentMessageState{
			PublicKey: &s.m.identity.PublicKey, WhisperTimestamp: old,
		},
	}
	metadata := &protobuf.ThreadMetadata{
		ChatId: chat.ID, ThreadId: threadID, Clock: old, Name: "Delayed thread",
		CreatorId:   contacts.ContactIDFromPublicKey(&s.m.identity.PublicKey),
		MessageType: protobuf.MessageType_COMMUNITY_CHAT,
	}
	s.Require().NoError(s.m.HandleThreadMetadata(context.Background(), state, metadata, nil))
	s.Require().Len(state.Response.Threads(), 1)
	s.Require().Equal(now, state.Response.Threads()[0].LastActivityAt)
	s.Require().False(state.Response.Threads()[0].Archived)
}

func (s *MessengerThreadsSuite) TestSenderCanEditThreadRequiresVerifiedCreatorInOneToOneChat() {
	chat := CreateOneToOneChat("thread-editor", &s.m.identity.PublicKey, s.m.getTimesource())
	creatorID := contacts.ContactIDFromPublicKey(&s.m.identity.PublicKey)

	allowed, err := s.m.senderCanEditThread(chat, &Thread{CreatorID: creatorID}, &s.m.identity.PublicKey)
	s.Require().NoError(err)
	s.Require().True(allowed)

	allowed, err = s.m.senderCanEditThread(chat, &Thread{}, &s.m.identity.PublicKey)
	s.Require().NoError(err)
	s.Require().False(allowed)

	allowed, err = s.m.senderCanEditThread(chat, &Thread{CreatorID: creatorID}, nil)
	s.Require().ErrorIs(err, ErrThreadSenderRequired)
	s.Require().False(allowed)
}

func (s *MessengerThreadsSuite) TestCreateThreadSucceedsWithExistingParent() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Save parent message
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.Text = "This is a test thread message"
	parentMsg.ChatMessage.Text = "This is a test thread message"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	// Create thread
	response, err := s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Len(response.Threads(), 1)

	thread := response.Threads()[0]
	s.Require().Equal("parent-id", thread.ThreadID)
	s.Require().Equal(chat.ID, thread.ChatID)
	s.Require().Equal("parent-id", thread.ParentMessageID)
	// Name should be normalized from parent text (trimmed to 50 characters)
	s.Require().Equal("This is a test thread message", thread.Name)
}

func (s *MessengerThreadsSuite) TestResolveDirectThreadChatID() {
	for _, scenario := range []string{"valid", "missing-root", "missing-thread", "wrong-chat", "wrong-parent", "inactive", "public", "deleted", "deleted-for-me", "hidden", "reply"} {
		s.Run(scenario, func() {
			peer, err := crypto.GenerateKey()
			s.Require().NoError(err)
			chat := CreateOneToOneChat(scenario, &peer.PublicKey, s.m.getTimesource())
			if scenario == "inactive" {
				chat.Active = false
			}
			if scenario == "public" {
				chat.ChatType = ChatTypePublic
			}
			s.Require().NoError(s.m.SaveChat(chat))
			parent := buildTestMessage(*chat)
			parent.ID = "root-" + scenario
			parent.Deleted = scenario == "deleted"
			parent.DeletedForMe = scenario == "deleted-for-me"
			if scenario == "reply" {
				threadID := "another-root"
				parent.ThreadId = &threadID
			}
			if scenario != "missing-root" {
				s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))
				if scenario == "hidden" {
					s.Require().NoError(s.m.persistence.HideMessage(parent.ID))
				}
			}
			if scenario != "missing-thread" {
				chatID, parentID := chat.ID, parent.ID
				if scenario == "wrong-chat" {
					chatID = "another-chat"
				}
				if scenario == "wrong-parent" {
					parentID = "another-parent"
				}
				s.Require().NoError(s.m.persistence.UpsertThread(parent.ID, chatID, parentID, "Thread"))
			}
			chatID, err := s.m.ResolveDirectThreadChatID(parent.ID)
			if scenario == "valid" {
				s.Require().NoError(err)
				s.Require().Equal(chat.ID, chatID)
			} else {
				s.Require().Error(err)
				s.Require().Empty(chatID)
			}
		})
	}
	s.m.featureFlags.Threads = false
	_, err := s.m.ResolveDirectThreadChatID("root-valid")
	s.Require().ErrorIs(err, ErrThreadFeatureDisabled)
}

func (s *MessengerThreadsSuite) TestResolveDirectThreadAcrossParticipants() {
	peer := s.newMessenger()
	peer.featureFlags.Threads = true
	for _, pair := range [][2]*Messenger{{s.m, peer}, {peer, s.m}} {
		viewer, other := pair[0], pair[1]
		chat := CreateOneToOneChat("peer", &other.identity.PublicKey, viewer.getTimesource())
		s.Require().NoError(viewer.SaveChat(chat))
		parent := buildTestMessage(*chat)
		parent.ID = "shared-root"
		s.Require().NoError(viewer.SaveMessages([]*common.Message{parent}))
		s.Require().NoError(viewer.persistence.UpsertThread(parent.ID, chat.ID, parent.ID, "Thread"))
		chatID, err := viewer.ResolveDirectThreadChatID(parent.ID)
		s.Require().NoError(err)
		s.Require().Equal(chat.ID, chatID)
	}
}

func (s *MessengerThreadsSuite) TestEditThreadUpdatesMetadataWithoutChangingParent() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parent := buildTestMessage(*chat)
	parent.ID = "parent-id"
	parent.Text = "Original parent message"
	parent.ChatMessage.Text = parent.Text
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))
	_, err := s.m.CreateThread(chat.ID, parent.ID)
	s.Require().NoError(err)

	normalizedName := strings.Repeat("👩🏽‍💻", common.MaxThreadNameLengthForRenaming)
	name := " \n" + normalizedName + "\t "
	response, err := s.m.EditThread(context.Background(), &requests.EditThread{
		ChatID: chat.ID, ThreadID: parent.ID, Name: &name,
	})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(normalizedName, response.Threads()[0].Name)
	s.Require().NotEmpty(response.Threads()[0].CreatorID)

	overlong := normalizedName + "a"
	_, err = s.m.EditThread(context.Background(), &requests.EditThread{
		ChatID: chat.ID, ThreadID: parent.ID, Name: &overlong,
	})
	s.Require().ErrorIs(err, requests.ErrEditThreadNameTooLongForRenaming)
	thread, err := s.m.persistence.ThreadByID(chat.ID, parent.ID)
	s.Require().NoError(err)
	s.Require().Equal(normalizedName, thread.Name)

	storedParent, err := s.m.MessageByID(parent.ID)
	s.Require().NoError(err)
	s.Require().Equal("Original parent message", storedParent.Text)
}

func (s *MessengerThreadsSuite) TestCreateThreadRejectsParentAlreadyInThread() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	threadID := "existing-thread"
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "thread-reply"
	parentMsg.ChatMessage.ThreadId = &threadID
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	_, err := s.m.CreateThread(chat.ID, parentMsg.ID)
	s.Require().ErrorIs(err, ErrThreadParentInThread)

	threads, err := s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Empty(threads)
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageWithExplicitName() {
	chat := s.createJoinedOneToOneThreadChat()

	message := buildTestMessage(*chat)
	message.Text = "Full message in the new thread"
	message.ChatMessage.Text = message.Text

	response, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{
		Message:    message,
		ThreadName: "  A custom\nthread name  ",
	})
	s.Require().NoError(err)
	s.Require().Len(response.Messages(), 1)
	s.Require().Len(response.Threads(), 1)

	thread := response.Threads()[0]
	s.Require().Equal("A custom thread name", thread.Name)
	s.Require().Equal(uint(1), thread.MessagesCount)

	var root *common.Message
	for _, responseMessage := range response.Messages() {
		if responseMessage.ID == thread.ThreadID {
			root = responseMessage
			break
		}
	}
	s.Require().NotNil(root)
	s.Require().Equal(message.Text, root.Text)
	s.Require().Equal(protobuf.ChatMessage_TEXT_PLAIN, root.ContentType)
	s.Require().Empty(root.GetThreadId())
	s.Require().Empty(root.ResponseTo)

	s.Require().Equal(thread.ThreadID, message.ID)
	s.Require().Empty(message.GetThreadId())
	s.Require().Empty(message.ResponseTo)

	threadMessages, cursor, err := s.m.MessageByChatID(chat.ID, thread.ThreadID, "", 10)
	s.Require().NoError(err)
	s.Require().Empty(cursor)
	s.Require().Empty(threadMessages)
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageWithAlbum() {
	sender, receiver := s.m, s.newMessenger()
	receiver.featureFlags.Threads = true
	senderChat := CreateOneToOneChat("album receiver", &receiver.identity.PublicKey, sender.getTimesource())
	receiverChat := CreateOneToOneChat("album sender", &sender.identity.PublicKey, receiver.getTimesource())
	s.Require().NoError(sender.SaveChat(senderChat))
	s.Require().NoError(receiver.SaveChat(receiverChat))
	_, err := sender.Join(senderChat)
	s.Require().NoError(err)
	_, err = receiver.Join(receiverChat)
	s.Require().NoError(err)

	message := buildTestMessage(*senderChat)
	message.Text = "Album caption"

	paths := []string{"../images/testdata/status.png", "../images/testdata/elephant.jpg", "../images/testdata/2x1.png"}
	response, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{
		Message: message, ImagePaths: paths,
	})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Len(response.Messages(), len(paths))

	thread := response.Threads()[0]
	s.Require().Equal("Album caption", thread.Name)
	s.Require().Equal(uint(1), thread.MessagesCount)
	root, err := s.m.persistence.MessageByID(thread.ParentMessageID)
	s.Require().NoError(err)
	s.Require().True(root.GetStartsThread())
	s.Require().Equal(thread.ThreadID, root.ID)
	s.Require().Equal("Album caption", root.Text)
	s.Require().NotEmpty(root.GetImage().GetAlbumId())
	s.Require().NotEmpty(root.GetImage().GetPayload())
	for _, image := range response.Messages() {
		s.Require().Empty(image.GetThreadId())
		s.Require().Equal(root.GetImage().GetAlbumId(), image.GetImage().GetAlbumId())
		s.Require().Equal(uint32(len(paths)), image.GetImage().GetAlbumImagesCount())
	}
	replies, _, err := sender.MessageByChatID(senderChat.ID, thread.ThreadID, "", 10)
	s.Require().NoError(err)
	s.Require().Empty(replies)

	receivedImages := make(map[string]bool)
	var receivedThread bool
	_, err = WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, image := range response.Messages() {
			if image.GetImage().GetAlbumId() == root.GetImage().GetAlbumId() {
				s.Require().Empty(image.GetThreadId())
				receivedImages[image.ID] = true
			}
		}
		for _, received := range response.Threads() {
			if received.ThreadID == thread.ThreadID && received.MessagesCount == 1 {
				s.Require().Equal("Album caption", received.Name)
				receivedThread = true
			}
		}
		return len(receivedImages) == len(paths) && receivedImages[thread.ThreadID] && receivedThread
	}, "thread root album and metadata not received")
	s.Require().NoError(err)
	for _, messenger := range []*Messenger{sender, receiver} {
		chat := senderChat
		if messenger == receiver {
			chat = receiverChat
		}
		replies, rootAlbum, cursor, err := messenger.ChatMessagesPage(chat.ID, thread.ThreadID, "", 1)
		s.Require().NoError(err)
		s.Require().Empty(replies)
		s.Require().Empty(cursor)
		s.Require().Len(rootAlbum, len(paths))
		s.Require().Equal(thread.ThreadID, rootAlbum[0].ID)
		s.Require().True(rootAlbum[0].GetStartsThread())
		s.Require().False(rootAlbum[1].GetStartsThread())
		for _, image := range rootAlbum {
			s.Require().NotEmpty(image.GetImage().GetPayload())
		}
	}

	for _, text := range []string{"First reply", "Second reply"} {
		reply := buildTestMessage(*senderChat)
		reply.Text = text
		reply.ThreadId = &thread.ThreadID
		_, err := sender.SendChatMessage(context.Background(), reply)
		s.Require().NoError(err)
	}
	first, rootAlbum, cursor, err := sender.ChatMessagesPage(senderChat.ID, thread.ThreadID, "", 1)
	s.Require().NoError(err)
	s.Require().Len(first, 1)
	s.Require().Len(rootAlbum, len(paths))
	s.Require().NotEmpty(cursor)
	second, rootAlbum, nextCursor, err := sender.ChatMessagesPage(senderChat.ID, thread.ThreadID, cursor, 1)
	s.Require().NoError(err)
	s.Require().Len(second, 1)
	s.Require().NotEqual(first[0].ID, second[0].ID)
	s.Require().Empty(rootAlbum)
	s.Require().Empty(nextCursor)

	s.Run("root outside the requested chat", func() {
		otherChat := CreatePublicChat("unrelated chat", sender.getTimesource())
		s.Require().NoError(sender.SaveChat(otherChat))
		const otherThreadID = "thread-with-unavailable-root"
		s.Require().NoError(sender.persistence.UpsertThread(otherThreadID, otherChat.ID, thread.ParentMessageID, "Pending root"))
		_, missingRoot, _, err := sender.ChatMessagesPage(otherChat.ID, otherThreadID, "", 1)
		s.Require().NoError(err)
		s.Require().Empty(missingRoot)
	})

	s.Run("hidden root and album member", func() {
		_, album, _, err := sender.ChatMessagesPage(senderChat.ID, thread.ThreadID, "", 1)
		s.Require().NoError(err)
		s.Require().Len(album, len(paths))
		s.Require().NoError(sender.persistence.HideMessage(album[1].ID))

		replies, visibleAlbum, visibleCursor, err := sender.ChatMessagesPage(senderChat.ID, thread.ThreadID, "", 1)
		s.Require().NoError(err)
		s.Require().Len(visibleAlbum, 2)
		s.Require().Equal(album[0].ID, visibleAlbum[0].ID)
		s.Require().Equal(album[2].ID, visibleAlbum[1].ID)
		s.Require().Equal(first[0].ID, replies[0].ID)
		s.Require().Equal(cursor, visibleCursor)
		unfiltered, err := sender.persistence.albumMessages(senderChat.ID, root.GetImage().GetAlbumId())
		s.Require().NoError(err)
		s.Require().Len(unfiltered, len(paths))

		s.Require().NoError(sender.persistence.HideMessage(album[0].ID))
		replies, visibleAlbum, visibleCursor, err = sender.ChatMessagesPage(senderChat.ID, thread.ThreadID, "", 1)
		s.Require().NoError(err)
		s.Require().Empty(visibleAlbum)
		s.Require().Len(replies, 1)
		s.Require().Equal(first[0].ID, replies[0].ID)
		s.Require().Equal(cursor, visibleCursor)
	})
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageWithNamedSingleImage() {
	chat := s.createJoinedOneToOneThreadChat()
	message := buildTestMessage(*chat)
	message.Text = ""
	response, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{
		Message: message, ThreadName: "Photo", ImagePaths: []string{"../images/testdata/status.png"},
	})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Len(response.Messages(), 1)
	s.Require().Equal("Photo", response.Threads()[0].Name)
	root := response.Messages()[0]
	s.Require().Equal(response.Threads()[0].ThreadID, root.ID)
	s.Require().Equal(protobuf.ChatMessage_IMAGE, root.ContentType)
	s.Require().Empty(root.GetImage().GetAlbumId())
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageRejectsInvalidAlbumBeforeSending() {
	chat := s.createJoinedOneToOneThreadChat()
	message := buildTestMessage(*chat)
	_, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{
		Message: message, ThreadName: "Album", ImagePaths: []string{
			"../images/testdata/status.png", filepath.Join(s.T().TempDir(), "missing.png"),
		},
	})
	s.Require().Error(err)
	messages, _, err := s.m.MessageByChatID(chat.ID, "", "", 10)
	s.Require().NoError(err)
	s.Require().Empty(messages)
	threads, err := s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Empty(threads)
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageKeepsFullTextWhenNameOmitted() {
	chat := s.createJoinedOneToOneThreadChat()

	message := buildTestMessage(*chat)
	message.Text = "  " + strings.Repeat("👩🏽‍💻", 51) + "\n  "
	message.ChatMessage.Text = message.Text

	response, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{Message: message})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)

	expectedName := strings.Repeat("👩🏽‍💻", common.MaxThreadNameLength)
	thread := response.Threads()[0]
	s.Require().Equal(expectedName, thread.Name)
	for _, responseMessage := range response.Messages() {
		if responseMessage.ID == thread.ThreadID {
			s.Require().Equal(message.Text, responseMessage.Text)
			return
		}
	}
	s.T().Fatal("thread root message was not returned")
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessagePreservesRootPreviews() {
	chat := s.createJoinedOneToOneThreadChat()

	message := buildTestMessage(*chat)
	message.Text = "First message with previews"
	message.ChatMessage.Text = message.Text
	message.EnsName = "alice.eth"
	message.LinkPreviews = []common.LinkPreview{{
		Type:  protobuf.UnfurledLink_LINK,
		URL:   "https://example.com",
		Title: "Example",
	}}
	message.StatusLinkPreviews = []common.StatusLinkPreview{{
		URL: "https://status.app/u/alice",
		Contact: &common.StatusContactLinkPreview{
			PublicKey:   crypto.PubkeyToHex(&s.m.identity.PublicKey),
			DisplayName: "Alice",
		},
	}}

	response, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{Message: message})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)

	threadID := response.Threads()[0].ThreadID
	root, err := s.m.MessageByID(threadID)
	s.Require().NoError(err)
	s.Require().Equal(message.ID, root.ID)
	s.Require().Len(root.UnfurledLinks, 1)
	s.Require().Equal("https://example.com", root.UnfurledLinks[0].Url)
	s.Require().Equal("Example", root.UnfurledLinks[0].Title)
	s.Require().NotNil(root.UnfurledStatusLinks)
	s.Require().Len(root.UnfurledStatusLinks.UnfurledStatusLinks, 1)
	statusPreview := root.UnfurledStatusLinks.UnfurledStatusLinks[0]
	s.Require().Equal("https://status.app/u/alice", statusPreview.Url)
	s.Require().NotNil(statusPreview.GetContact())
	s.Require().Equal("Alice", statusPreview.GetContact().DisplayName)
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessagePreservesEmojiContentType() {
	chat := s.createJoinedOneToOneThreadChat()
	message := buildTestMessage(*chat)
	message.Text = "😀"
	message.ContentType = protobuf.ChatMessage_EMOJI

	response, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{Message: message})
	s.Require().NoError(err)
	s.Require().Len(response.Messages(), 1)
	s.Require().Equal(protobuf.ChatMessage_EMOJI, response.Messages()[0].ContentType)
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageRequiresThreadNameOrMessageText() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	message := buildTestMessage(*chat)
	message.Text = " \n "
	message.ChatMessage.Text = message.Text

	_, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{Message: message})
	s.Require().EqualError(err, "thread name or message text is required")

	messages, cursor, err := s.m.MessageByChatID(chat.ID, "", "", 10)
	s.Require().NoError(err)
	s.Require().Empty(cursor)
	s.Require().Empty(messages)
}

func (s *MessengerThreadsSuite) TestCreateThreadResendsMetadataWhenRetriedByCreator() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Save parent message
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	// Create thread first time
	response, err := s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)

	name := strings.Repeat("👩🏽‍💻", common.MaxThreadNameLengthForRenaming)
	_, err = s.m.EditThread(context.Background(), &requests.EditThread{ChatID: chat.ID, ThreadID: "parent-id", Name: &name})
	s.Require().NoError(err)
	var renameClock uint64
	s.Require().NoError(s.m.persistence.db.QueryRow(
		`SELECT metadata_clock FROM threads WHERE chat_id = ? AND thread_id = ?`, chat.ID, "parent-id",
	).Scan(&renameClock))

	// Retrying as the creator resends creation metadata after a delivery failure.
	response, err = s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal("parent-id", response.Threads()[0].ThreadID)
	s.Require().Equal(name, response.Threads()[0].Name)
	var retryClock uint64
	s.Require().NoError(s.m.persistence.db.QueryRow(
		`SELECT metadata_clock FROM threads WHERE chat_id = ? AND thread_id = ?`, chat.ID, "parent-id",
	).Scan(&retryClock))
	s.Require().Equal(renameClock, retryClock)
}

func (s *MessengerThreadsSuite) TestCreateThreadFailsWhenFeatureFlagDisabled() {
	s.m.featureFlags.Threads = false

	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Save parent message
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	// Attempt to create thread when disabled
	_, err := s.m.CreateThread(chat.ID, "parent-id")
	s.Require().Error(err)
	s.Require().Contains(err.Error(), "threads feature is disabled")
}

func (s *MessengerThreadsSuite) TestThreadByID() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	s.Require().NoError(s.m.persistence.UpsertThread("thread-id", chat.ID, "thread-id", "Thread"))

	thread, err := s.m.ThreadByID(chat.ID, "thread-id")
	s.Require().NoError(err)
	s.Require().Equal(chat.ID, thread.ChatID)
	s.Require().Equal("thread-id", thread.ThreadID)
	s.Require().Equal("Thread", thread.Name)

	_, err = s.m.ThreadByID("another-chat", "thread-id")
	s.Require().ErrorIs(err, common.ErrRecordNotFound)

	s.m.featureFlags.Threads = false
	_, err = s.m.ThreadByID(chat.ID, "thread-id")
	s.Require().ErrorIs(err, ErrThreadFeatureDisabled)
}

func (s *MessengerThreadsSuite) TestThreadsByChatID() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Save two parent messages
	parent1 := buildTestMessage(*chat)
	parent1.ID = "parent-1"
	parent1.Text = "First thread"
	parent1.ChatMessage.Text = "First thread"
	parent1.Clock = 1

	parent2 := buildTestMessage(*chat)
	parent2.ID = "parent-2"
	parent2.Text = "Second thread"
	parent2.ChatMessage.Text = "Second thread"
	parent2.Clock = 2

	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent1, parent2}))

	// Create two threads
	_, err := s.m.CreateThread(chat.ID, "parent-1")
	s.Require().NoError(err)
	_, err = s.m.CreateThread(chat.ID, "parent-2")
	s.Require().NoError(err)

	// List threads
	threads, err := s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Len(threads, 2)
	s.Require().Equal("parent-2", threads[0].ThreadID)
	s.Require().Equal("parent-1", threads[1].ThreadID)

	// Verify thread data
	threadIDs := make(map[string]*Thread)
	for _, thread := range threads {
		threadIDs[thread.ThreadID] = thread
	}
	s.Require().Contains(threadIDs, "parent-1")
	s.Require().Contains(threadIDs, "parent-2")
	s.Require().Equal("First thread", threadIDs["parent-1"].Name)
	s.Require().Equal("Second thread", threadIDs["parent-2"].Name)
}

func (s *MessengerThreadsSuite) TestThreadsByChatIDs() {
	otherKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	thirdKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	chat1 := CreateOneToOneChat("test-user-1", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat1))
	chat2 := CreateOneToOneChat("test-user-2", &otherKey.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat2))
	chatWithoutThreads := CreateOneToOneChat("test-user-3", &thirdKey.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chatWithoutThreads))

	parent1 := buildTestMessage(*chat1)
	parent1.ID = "parent-1"
	parent1.Text = "First thread"
	parent1.ChatMessage.Text = "First thread"

	parent2 := buildTestMessage(*chat2)
	parent2.ID = "parent-2"
	parent2.Text = "Second thread"
	parent2.ChatMessage.Text = "Second thread"

	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent1, parent2}))

	_, err = s.m.CreateThread(chat1.ID, "parent-1")
	s.Require().NoError(err)
	_, err = s.m.CreateThread(chat2.ID, "parent-2")
	s.Require().NoError(err)

	threads, err := s.m.ThreadsByChatIDs([]string{chat1.ID, chat2.ID, chatWithoutThreads.ID})
	s.Require().NoError(err)
	s.Require().Len(threads, 2)

	byChat := make(map[string]*Thread)
	for _, thread := range threads {
		byChat[thread.ChatID] = thread
	}
	s.Require().Equal("parent-1", byChat[chat1.ID].ThreadID)
	s.Require().Equal("parent-2", byChat[chat2.ID].ThreadID)
	s.Require().NotContains(byChat, chatWithoutThreads.ID)
	s.Require().Zero(byChat[chat1.ID].MessagesCount)
	s.Require().Zero(byChat[chat1.ID].ParticipantsCount)
	s.Require().Empty(byChat[chat1.ID].ParticipantsPreviewIDs)
	s.Require().Nil(byChat[chat1.ID].LastMessage)

	// A chat that was never requested must not leak in.
	threads, err = s.m.ThreadsByChatIDs([]string{chat1.ID})
	s.Require().NoError(err)
	s.Require().Len(threads, 1)
	s.Require().Equal(chat1.ID, threads[0].ChatID)

	threads, err = s.m.ThreadsByChatIDs(nil)
	s.Require().NoError(err)
	s.Require().Empty(threads)
}

func (s *MessengerThreadsSuite) TestThreadsByChatIDsBatchesAndGloballyOrdersResults() {
	chatIDs := make([]string, 0, 1000)
	chatIDs = append(chatIDs, "chat-z")
	for i := 0; i < 998; i++ {
		chatIDs = append(chatIDs, fmt.Sprintf("chat-middle-%03d", i))
	}
	chatIDs = append(chatIDs, "chat-a")

	s.Require().NoError(s.m.persistence.UpsertThread("thread-z", "chat-z", "parent-z", "Zeta"))
	s.Require().NoError(s.m.persistence.UpsertThread("thread-a", "chat-a", "parent-a", "Alpha"))

	threads, err := s.m.ThreadsByChatIDs(chatIDs)
	s.Require().NoError(err)
	s.Require().Equal([]string{"chat-a", "chat-z"}, []string{threads[0].ChatID, threads[1].ChatID})
}

func (s *MessengerThreadsSuite) TestThreadsIncludeUnreadCounts() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.From = "parent-author"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	_, err := s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)

	threadID := "parent-id"
	unreadReply := buildTestMessage(*chat)
	unreadReply.ID = "reply-unread"
	unreadReply.Text = "Unread reply"
	unreadReply.ChatMessage.Text = "Unread reply"
	unreadReply.ChatMessage.ThreadId = &threadID
	unreadReply.ResponseTo = "parent-id"
	unreadReply.Mentioned = true
	unreadReply.Seen = false

	seenReply := buildTestMessage(*chat)
	seenReply.ID = "reply-seen"
	seenReply.Text = "Seen reply"
	seenReply.ChatMessage.Text = "Seen reply"
	seenReply.ChatMessage.ThreadId = &threadID
	seenReply.ResponseTo = "parent-id"
	seenReply.Mentioned = true
	seenReply.Seen = true

	s.Require().NoError(s.m.SaveMessages([]*common.Message{unreadReply, seenReply}))

	threads, err := s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Len(threads, 1)
	s.Require().Equal(uint(1), threads[0].UnviewedMessagesCount)
	s.Require().Equal(uint(1), threads[0].UnviewedMentionsCount)
	s.Require().Zero(threads[0].MessagesCount)
	s.Require().Empty(threads[0].ParticipantsPreviewIDs)
	s.Require().Nil(threads[0].LastMessage)

	thread, err := s.m.persistence.ThreadWithSummaryByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint(1), thread.UnviewedMessagesCount)
	s.Require().Equal(uint(1), thread.UnviewedMentionsCount)
	s.Require().Equal(uint(3), thread.MessagesCount)
	s.Require().NotEmpty(thread.ParticipantsPreviewIDs)
	s.Require().NotNil(thread.LastMessage)
}

func (s *MessengerThreadsSuite) TestThreadSummariesByParentMessageIDsHonorsParticipantPreviewLimit() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.From = "creator"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))
	s.Require().NoError(s.m.persistence.UpsertThread("thread-id", chat.ID, parentMsg.ID, "Thread"))

	threadID := "thread-id"
	var replies []*common.Message
	for index, participant := range []string{"alice", "bob", "carol"} {
		reply := buildTestMessage(*chat)
		reply.ID = participant
		reply.From = participant
		reply.Clock = uint64(index + 1)
		reply.ChatMessage.ThreadId = &threadID
		replies = append(replies, reply)
	}
	s.Require().NoError(s.m.SaveMessages(replies))

	threads, err := s.m.ThreadSummariesByParentMessageIDs(chat.ID, []string{parentMsg.ID}, 2)
	s.Require().NoError(err)
	s.Require().Len(threads, 1)
	s.Require().Equal(uint(4), threads[0].ParticipantsCount)
	s.Require().Equal([]string{"creator", "carol"}, threads[0].ParticipantsPreviewIDs)
}

func (s *MessengerThreadsSuite) TestMessagesWithThreadSummariesMatchesPaginatedReads() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	for i := 0; i < 5; i++ {
		parent := buildTestMessage(*chat)
		parent.ID = fmt.Sprintf("parent-%d", i)
		parent.Clock = uint64(i + 1)
		parent.From = "creator"
		s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))
		if i == 0 {
			continue // Include a page with no threads.
		}
		threadID := fmt.Sprintf("thread-%d", i)
		s.Require().NoError(s.m.persistence.UpsertThread(threadID, chat.ID, parent.ID, "Thread"))
		for j := 0; j < 3; j++ {
			reply := buildTestMessage(*chat)
			reply.ID = fmt.Sprintf("reply-%d-%d", i, j)
			reply.From = fmt.Sprintf("author-%d", j)
			reply.Clock = uint64(10 + j)
			reply.ChatMessage.ThreadId = &threadID
			s.Require().NoError(s.m.SaveMessages([]*common.Message{reply}))
		}
	}

	cursor := ""
	seen := 0
	for {
		messages, nextCursor, err := s.m.MessageByChatID(chat.ID, "", cursor, 2)
		s.Require().NoError(err)
		page, err := s.m.MessagesWithThreadSummaries(chat.ID, cursor, 2, 2)
		s.Require().NoError(err)
		s.Require().Equal(messages, page.Messages)
		s.Require().Equal(nextCursor, page.Cursor)
		s.Require().Empty(page.ThreadSummariesError)
		parentIDs := make([]string, 0, len(messages))
		for _, message := range messages {
			s.Require().NotNil(message.HasThread)
			s.Require().Equal(message.ID != "parent-0", *message.HasThread)
			parentIDs = append(parentIDs, message.ID)
		}
		threads, err := s.m.ThreadSummariesByParentMessageIDs(chat.ID, parentIDs, 2)
		s.Require().NoError(err)
		s.Require().Equal(threads, page.Threads)
		for _, thread := range page.Threads {
			s.Require().Equal(uint(4), thread.MessagesCount)
			s.Require().Equal(uint(4), thread.ParticipantsCount)
			s.Require().Len(thread.ParticipantsPreviewIDs, 2)
		}
		seen += len(page.Messages)
		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}
	s.Require().Equal(5, seen)
}

func (s *MessengerThreadsSuite) TestMessagesWithThreadSummariesIncludesAlbumRootAcrossPages() {
	chat := CreateOneToOneChat("album-history", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	saveImage := func(id, albumID string, clock uint64, startsThread bool) {
		message := buildTestMessage(*chat)
		message.ID = id
		message.Clock = clock
		message.ContentType = protobuf.ChatMessage_IMAGE
		message.StartsThread = startsThread
		message.Payload = &protobuf.ChatMessage_Image{Image: &protobuf.ImageMessage{AlbumId: albumID, AlbumImagesCount: 2}}
		s.Require().NoError(s.m.SaveMessages([]*common.Message{message}))
	}
	saveImage("root", "thread-album", 1, true)
	saveImage("sibling", "thread-album", 2, false)
	s.Require().NoError(s.m.persistence.UpsertThread("root", chat.ID, "root", "Photos"))

	messages, cursor, err := s.m.MessageByChatID(chat.ID, "", "", 1)
	s.Require().NoError(err)
	s.Require().Len(messages, 1)
	s.Require().NotEmpty(cursor)
	page, err := s.m.MessagesWithThreadSummaries(chat.ID, "", 1, 6)
	s.Require().NoError(err)
	s.Require().Empty(page.ThreadSummariesError)
	s.Require().Equal(cursor, page.Cursor)
	s.Require().Len(page.Messages, 2)
	s.Require().Equal("sibling", page.Messages[0].ID)
	s.Require().Equal("root", page.Messages[1].ID)
	s.Require().True(page.Messages[1].GetStartsThread())
	s.Require().Len(page.Threads, 1)
	s.Require().Equal("Photos", page.Threads[0].Name)
	s.Require().Equal("root", page.Threads[0].ParentMessageID)

	next, err := s.m.MessagesWithThreadSummaries(chat.ID, cursor, 1, 6)
	s.Require().NoError(err)
	s.Require().Len(next.Messages, 1)
	s.Require().Equal("root", next.Messages[0].ID)
	s.Require().Empty(next.Cursor)
	s.Require().Len(next.Threads, 1)

	s.Require().NoError(s.m.persistence.HideMessage("root"))
	hidden, err := s.m.MessagesWithThreadSummaries(chat.ID, "", 1, 6)
	s.Require().NoError(err)
	s.Require().Len(hidden.Messages, 1)
	s.Require().Equal("sibling", hidden.Messages[0].ID)
	s.Require().Empty(hidden.Threads)

	saveImage("ordinary-first", "ordinary-album", 3, false)
	saveImage("ordinary-second", "ordinary-album", 4, false)
	ordinary, err := s.m.MessagesWithThreadSummaries(chat.ID, "", 1, 6)
	s.Require().NoError(err)
	s.Require().Len(ordinary.Messages, 1)
	s.Require().Equal("ordinary-second", ordinary.Messages[0].ID)
	s.Require().Empty(ordinary.Threads)
}

func (s *MessengerThreadsSuite) TestMessagesWithThreadSummariesEmptyAndDisabled() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	page, err := s.m.MessagesWithThreadSummaries(chat.ID, "", 20, 6)
	s.Require().NoError(err)
	s.Require().Empty(page.Messages)
	s.Require().NotNil(page.Threads)
	s.Require().Empty(page.Threads)
	parent := buildTestMessage(*chat)
	parent.ID = "parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))
	s.Require().NoError(s.m.persistence.UpsertThread("thread", chat.ID, parent.ID, "Thread"))
	s.m.featureFlags.Threads = false
	page, err = s.m.MessagesWithThreadSummaries(chat.ID, "", 20, 6)
	s.Require().NoError(err)
	s.Require().Len(page.Messages, 1)
	s.Require().Empty(page.Threads)
	s.Require().Empty(page.ThreadSummariesError)
	_, err = s.m.MessagesWithThreadSummaries("missing-chat", "", 20, 6)
	s.Require().ErrorIs(err, ErrChatNotFound)
}

func (s *MessengerThreadsSuite) TestMessagesWithThreadSummariesPreservesMessagesOnSummaryFailure() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	parent := buildTestMessage(*chat)
	parent.ID = "parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))
	// Break only the summary query in this disposable test database.
	_, err := s.m.persistence.db.Exec("DROP TABLE threads")
	s.Require().NoError(err)
	page, err := s.m.MessagesWithThreadSummaries(chat.ID, "", 20, 6)
	s.Require().NoError(err)
	s.Require().Len(page.Messages, 1)
	s.Require().Equal(parent.ID, page.Messages[0].ID)
	s.Require().Empty(page.Threads)
	s.Require().NotEmpty(page.ThreadSummariesError)
}

func (s *MessengerThreadsSuite) TestMessagesWithThreadSummariesSkipsPagesWithoutThreads() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	parent := buildTestMessage(*chat)
	parent.ID = "plain-parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))
	// Presence still works, but any summary metadata query would fail.
	_, err := s.m.persistence.db.Exec("ALTER TABLE threads RENAME COLUMN name TO unavailable_name")
	s.Require().NoError(err)
	page, err := s.m.MessagesWithThreadSummaries(chat.ID, "", 20, 6)
	s.Require().NoError(err)
	s.Require().Len(page.Messages, 1)
	s.Require().NotNil(page.Messages[0].HasThread)
	s.Require().False(*page.Messages[0].HasThread)
	s.Require().Empty(page.Threads)
	s.Require().Empty(page.ThreadSummariesError)
}

func (s *MessengerThreadsSuite) TestReactionsByMessageIDsSupportsTimeline() {
	s.Require().NoError(s.m.SaveChat(&Chat{ID: "timeline", ChatType: ChatTypeTimeline}))
	profileID := "@" + contacts.ContactIDFromPublicKey(&s.m.identity.PublicKey)
	s.Require().NoError(s.m.SaveMessages([]*common.Message{{
		ID: "profile-message", LocalChatID: profileID, From: testPK,
		ChatMessage: &protobuf.ChatMessage{Text: "Profile", Clock: 1},
	}}))
	s.Require().NoError(s.m.persistence.SaveEmojiReaction(&EmojiReaction{
		From: testPK, LocalChatID: profileID,
		EmojiReaction: &protobuf.EmojiReaction{MessageId: "profile-message", ChatId: profileID, Emoji: "1f600"},
	}))
	s.Require().NoError(s.m.persistence.SaveEmojiReaction(&EmojiReaction{
		From: "unrelated", LocalChatID: "unrelated-chat",
		EmojiReaction: &protobuf.EmojiReaction{MessageId: "profile-message", ChatId: "unrelated-chat", Emoji: "1f600"},
	}))
	reactions, err := s.m.EmojiReactionsByChatIDMessageIDs("timeline", []string{"profile-message"})
	s.Require().NoError(err)
	s.Require().Len(reactions, 1)
	s.Require().Equal(profileID, reactions[0].LocalChatID)
	_, err = s.m.EmojiReactionsByChatIDMessageIDs("missing-chat", []string{"profile-message"})
	s.Require().ErrorIs(err, ErrChatNotFound)
}

func (s *MessengerThreadsSuite) TestThreadSummaryUsesExplicitThreadAndParentIDs() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.From = "parent-author"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))
	s.Require().NoError(s.m.persistence.UpsertThread("thread-id", chat.ID, parentMsg.ID, "Thread"))

	threadID := "thread-id"
	reply := buildTestMessage(*chat)
	reply.ID = "reply-id"
	reply.From = "reply-author"
	reply.Text = "Latest reply"
	reply.ChatMessage.Text = "Latest reply"
	reply.ChatMessage.ThreadId = &threadID
	s.Require().NoError(s.m.SaveMessages([]*common.Message{reply}))

	thread, err := s.m.persistence.ThreadWithSummaryByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint(2), thread.MessagesCount)
	s.Require().Equal([]string{"parent-author", "reply-author"}, thread.ParticipantsPreviewIDs)
	s.Require().NotNil(thread.LastMessage)
	s.Require().Equal("reply-author", thread.LastMessage.From)
	s.Require().Equal("Latest reply", thread.LastMessage.Text)
}

func (s *MessengerThreadsSuite) TestAffectedThreadSummaryReflectsLastMessageEditAndDelete() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parent := buildTestMessage(*chat)
	parent.ID = "parent-id"
	parent.From = "creator"
	parent.Clock = 1
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))
	s.Require().NoError(s.m.persistence.UpsertThread("thread-id", chat.ID, parent.ID, "Thread"))

	threadID := "thread-id"
	previousReply := buildTestMessage(*chat)
	previousReply.ID = "previous-reply"
	previousReply.From = "alice"
	previousReply.Text = "Previous reply"
	previousReply.ChatMessage.Text = "Previous reply"
	previousReply.Clock = 2
	previousReply.ChatMessage.ThreadId = &threadID

	latestReply := buildTestMessage(*chat)
	latestReply.ID = "latest-reply"
	latestReply.From = "bob"
	latestReply.Text = "Original text"
	latestReply.ChatMessage.Text = "Original text"
	latestReply.Clock = 3
	latestReply.ChatMessage.ThreadId = &threadID
	s.Require().NoError(s.m.SaveMessages([]*common.Message{previousReply, latestReply}))

	latestReply.Text = "Edited text"
	latestReply.ChatMessage.Text = "Edited text"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{latestReply}))

	response := &MessengerResponse{}
	s.Require().NoError(s.m.addAffectedThreadToResponse(response, latestReply))
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal("Edited text", response.Threads()[0].LastMessage.Text)

	latestReply.Deleted = true
	s.Require().NoError(s.m.SaveMessages([]*common.Message{latestReply}))
	response = &MessengerResponse{}
	s.Require().NoError(s.m.addAffectedThreadToResponse(response, latestReply))
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(uint(2), response.Threads()[0].MessagesCount)
	s.Require().Equal(uint(2), response.Threads()[0].ParticipantsCount)
	s.Require().Equal("Previous reply", response.Threads()[0].LastMessage.Text)
}

func (s *MessengerThreadsSuite) TestThreadSummaryOrdersParticipantsByMostRecentParticipation() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.From = "parent-author"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))
	s.Require().NoError(s.m.persistence.UpsertThread("thread-id", chat.ID, parentMsg.ID, "Thread"))

	threadID := "thread-id"
	olderReply := buildTestMessage(*chat)
	olderReply.ID = "older-reply"
	olderReply.From = "older-participant"
	olderReply.Clock = 10
	olderReply.ChatMessage.ThreadId = &threadID

	recentReply := buildTestMessage(*chat)
	recentReply.ID = "recent-reply"
	recentReply.From = "recent-participant"
	recentReply.Clock = 30
	recentReply.ChatMessage.ThreadId = &threadID

	latestOlderReply := buildTestMessage(*chat)
	latestOlderReply.ID = "latest-older-reply"
	latestOlderReply.From = "older-participant"
	latestOlderReply.Clock = 20
	latestOlderReply.ChatMessage.ThreadId = &threadID

	replies := []*common.Message{olderReply, recentReply, latestOlderReply}
	for index, participant := range []string{"participant-3", "participant-4", "participant-5", "participant-6", "participant-7"} {
		reply := buildTestMessage(*chat)
		reply.ID = participant
		reply.From = participant
		reply.Clock = uint64(19 - index)
		reply.ChatMessage.ThreadId = &threadID
		replies = append(replies, reply)
	}

	s.Require().NoError(s.m.SaveMessages(replies))

	thread, err := s.m.persistence.ThreadWithSummaryByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint(8), thread.ParticipantsCount)
	s.Require().Equal([]string{
		"parent-author",
		"recent-participant",
		"older-participant",
		"participant-3",
		"participant-4",
		"participant-5",
	}, thread.ParticipantsPreviewIDs)
}

func (s *MessengerThreadsSuite) TestThreadUnreadCountsIgnoreInvisibleRepliesAndCountOneToOneRepliesAsMentions() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parent := buildTestMessage(*chat)
	parent.ID = "parent-id"
	parent.Text = "Parent"
	parent.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parent}))

	_, err := s.m.CreateThread(chat.ID, parent.ID)
	s.Require().NoError(err)

	threadID := parent.ID
	newReply := func(id string) *common.Message {
		reply := buildTestMessage(*chat)
		reply.ID = id
		reply.Seen = false
		reply.ChatMessage.ThreadId = &threadID
		return reply
	}

	visible := newReply("visible")
	hidden := newReply("hidden")
	deleted := newReply("deleted")
	deleted.Deleted = true
	deletedForMe := newReply("deleted-for-me")
	deletedForMe.DeletedForMe = true
	s.Require().NoError(s.m.SaveMessages([]*common.Message{visible, hidden, deleted, deletedForMe}))

	_, err = s.m.persistence.db.Exec(`UPDATE user_messages SET hide = 1 WHERE id = ?`, hidden.ID)
	s.Require().NoError(err)

	thread, err := s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint(1), thread.UnviewedMessagesCount)
	s.Require().Equal(uint(1), thread.UnviewedMentionsCount)

	threads, err := s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Len(threads, 1)
	s.Require().Equal(uint(1), threads[0].UnviewedMessagesCount)
	s.Require().Equal(uint(1), threads[0].UnviewedMentionsCount)

	batchThreads, err := s.m.ThreadsByChatIDs([]string{chat.ID})
	s.Require().NoError(err)
	s.Require().Len(batchThreads, 1)
	s.Require().Equal(uint(1), batchThreads[0].UnviewedMessagesCount)
	s.Require().Equal(uint(1), batchThreads[0].UnviewedMentionsCount)

	paginatedThreads, err := s.m.ThreadSummariesByParentMessageIDs(chat.ID, []string{parent.ID}, defaultThreadParticipantPreviewLimit)
	s.Require().NoError(err)
	s.Require().Len(paginatedThreads, 1)
	s.Require().Equal(uint(1), paginatedThreads[0].UnviewedMessagesCount)
	s.Require().Equal(uint(1), paginatedThreads[0].UnviewedMentionsCount)
}

func (s *MessengerThreadsSuite) TestAddThreadsToResponseUsesLocalChatIDForOneToOneChats() {
	receiver := s.m
	sender := s.newMessenger()
	receiver.featureFlags.Threads = true
	sender.featureFlags.Threads = true

	receiverChat := CreateOneToOneChat("sender", &sender.identity.PublicKey, receiver.getTimesource())
	senderChat := CreateOneToOneChat("receiver", &receiver.identity.PublicKey, sender.getTimesource())
	s.Require().NotEqual(receiverChat.ID, senderChat.ID)

	threadID := "parent-id"
	receivedReply := buildTestMessage(*senderChat)
	receivedReply.ID = "reply-id"
	receivedReply.Text = "Unread reply"
	receivedReply.ChatMessage.Text = "Unread reply"
	receivedReply.ChatMessage.ThreadId = &threadID
	receivedReply.LocalChatID = receiverChat.ID
	receivedReply.Mentioned = true
	receivedReply.Seen = false
	receivedReply.ThreadMetadataCreationAuthorized = true

	s.Require().NoError(receiver.persistence.SaveMessages([]*common.Message{receivedReply}))

	response := &MessengerResponse{}
	s.Require().NoError(receiver.addThreadsToResponse(response, []*common.Message{receivedReply}))
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(receiverChat.ID, response.Threads()[0].ChatID)
	s.Require().Equal(threadID, response.Threads()[0].ThreadID)
	s.Require().Equal(uint(1), response.Threads()[0].UnviewedMessagesCount)
	s.Require().Equal(uint(1), response.Threads()[0].UnviewedMentionsCount)
}

func (s *MessengerThreadsSuite) TestReceivedNewThreadRootSummaryInEitherDeliveryOrder() {
	creator, err := crypto.GenerateKey()
	s.Require().NoError(err)
	creatorID := contacts.ContactIDFromPublicKey(&creator.PublicKey)
	contact, err := contacts.BuildContact(creatorID, &creator.PublicKey)
	s.Require().NoError(err)
	s.m.allContacts.Store(creatorID, contact)
	chat := CreateOneToOneChat("root-summary", &creator.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	for _, delivery := range []string{"root-first", "metadata-first", "root-first-same-batch", "metadata-first-same-batch"} {
		s.Run(delivery, func() {
			root := buildTestMessage(*chat)
			root.ID = delivery
			root.From = creatorID
			root.Text = "Initial message"
			root.Timestamp = 12345
			root.StartsThread = true
			root.New = true
			metadata := &protobuf.ThreadMetadata{
				Clock: 10, ChatId: chat.ID, ThreadId: root.ID, Name: "Thread", CreatorId: creatorID,
				MessageType: protobuf.MessageType_ONE_TO_ONE,
			}
			handleMetadata := func(state *ReceivedMessageState) {
				state.CurrentMessageState = &CurrentMessageState{
					PublicKey: &creator.PublicKey, WhisperTimestamp: 10,
				}
				s.Require().NoError(s.m.HandleThreadMetadata(context.Background(), state, metadata, nil))
			}
			assertSummary := func(response *MessengerResponse) {
				s.Require().Len(response.Threads(), 1)
				thread := response.Threads()[0]
				s.Require().Equal(root.ID, thread.ThreadID)
				s.Require().Equal("Thread", thread.Name)
				s.Require().Equal(uint(1), thread.MessagesCount)
				s.Require().Equal(uint(1), thread.ParticipantsCount)
				s.Require().Equal([]string{creatorID}, thread.ParticipantsPreviewIDs)
				s.Require().NotNil(thread.LastMessage)
				s.Require().Equal(creatorID, thread.LastMessage.From)
				s.Require().Equal(root.Text, thread.LastMessage.Text)
				s.Require().Equal(root.Timestamp, thread.LastMessage.Timestamp)
				s.Require().False(thread.Followed)
			}

			state := s.m.buildMessageState()
			switch delivery {
			case "root-first":
				state.Response.AddMessage(root)
				response, err := s.m.saveDataAndPrepareResponse(state)
				s.Require().NoError(err)
				s.Require().Empty(response.Threads())
				state = s.m.buildMessageState()
				handleMetadata(state)
				assertSummary(state.Response)
			case "metadata-first":
				handleMetadata(state)
				s.Require().Zero(state.Response.Threads()[0].MessagesCount)
				state = s.m.buildMessageState()
				state.Response.AddMessage(root)
				response, err := s.m.saveDataAndPrepareResponse(state)
				s.Require().NoError(err)
				assertSummary(response)
			case "root-first-same-batch":
				state.Response.AddMessage(root)
				handleMetadata(state)
				response, err := s.m.saveDataAndPrepareResponse(state)
				s.Require().NoError(err)
				assertSummary(response)
			case "metadata-first-same-batch":
				handleMetadata(state)
				state.Response.AddMessage(root)
				response, err := s.m.saveDataAndPrepareResponse(state)
				s.Require().NoError(err)
				assertSummary(response)
			}

			reply := buildTestMessage(*chat)
			reply.ID = delivery + "-reply"
			reply.From = creatorID
			reply.Text = "A later reply"
			reply.Clock = root.Clock + 1
			reply.ThreadId = &root.ID
			state = s.m.buildMessageState()
			state.Response.AddMessage(reply)
			response, err := s.m.saveDataAndPrepareResponse(state)
			s.Require().NoError(err)
			s.Require().Len(response.Threads(), 1)
			s.Require().Equal(uint(2), response.Threads()[0].MessagesCount)
			s.Require().NotNil(response.Threads()[0].LastMessage)
			s.Require().Equal(reply.Text, response.Threads()[0].LastMessage.Text)
		})
	}
}

func (s *MessengerThreadsSuite) TestMessagesByThreadID() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Save parent message
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	// Create thread
	_, err := s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)

	// Save reply messages in thread
	threadID := "parent-id"
	reply1 := buildTestMessage(*chat)
	reply1.ID = "reply-1"
	reply1.Text = "First reply"
	reply1.ChatMessage.Text = "First reply"
	reply1.ChatMessage.ThreadId = &threadID
	reply1.ResponseTo = "parent-id"

	reply2 := buildTestMessage(*chat)
	reply2.ID = "reply-2"
	reply2.Text = "Second reply"
	reply2.ChatMessage.Text = "Second reply"
	reply2.ChatMessage.ThreadId = &threadID
	reply2.ResponseTo = "parent-id"

	s.Require().NoError(s.m.SaveMessages([]*common.Message{reply1, reply2}))

	// Retrieve thread messages
	msgs, cursor, err := s.m.MessageByChatID(chat.ID, "parent-id", "", 10)
	s.Require().NoError(err)
	s.Require().Len(msgs, 2)
	s.Require().Empty(cursor)

	// Verify message content
	for _, msg := range msgs {
		s.Require().Equal("parent-id", msg.GetThreadId())
		s.Require().True(msg.Text == "First reply" || msg.Text == "Second reply")
	}
}

func (s *MessengerThreadsSuite) TestSendChatMessageWithThread() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Save parent message
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	// Create thread
	_, err := s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)

	// Send message into thread
	threadID := "parent-id"
	msgToSend := buildTestMessage(*chat)
	msgToSend.Text = "Reply in thread"
	msgToSend.ChatMessage.Text = "Reply in thread"
	msgToSend.ChatMessage.ThreadId = &threadID

	response, err := s.m.SendChatMessage(context.Background(), msgToSend)
	s.Require().NoError(err)
	s.Require().NotNil(response)

	// Verify thread still exists and can be retrieved
	threads, err := s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Len(threads, 1)
	s.Require().Equal("parent-id", threads[0].ThreadID)
}

func (s *MessengerThreadsSuite) TestSendMessageToThreadCreatesThreadIfNotExists() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Save parent message
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	// Verify thread doesn't exist initially
	threads, err := s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Len(threads, 0)

	// Create thread explicitly
	_, err = s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)

	// Now send message to that thread
	threadID := "parent-id"
	msgToSend := buildTestMessage(*chat)
	msgToSend.Text = "Reply in thread"
	msgToSend.ChatMessage.Text = "Reply in thread"
	msgToSend.ChatMessage.ThreadId = &threadID

	resp, err := s.m.SendChatMessage(context.Background(), msgToSend)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Thread should still exist
	threads, err = s.m.ThreadsByChatID(chat.ID)
	s.Require().NoError(err)
	s.Require().Len(threads, 1)
	s.Require().Equal("parent-id", threads[0].ThreadID)
}

func (s *MessengerThreadsSuite) TestSendThreadMessageRejectsUnsupportedChatWithExistingThread() {
	chat := CreatePublicChat("thread-unsupported-chat", s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	threadID := "parent-id"
	s.Require().NoError(s.m.persistence.UpsertThread(threadID, chat.ID, threadID, "Parent"))

	message := buildTestMessage(*chat)
	message.ChatMessage.ThreadId = &threadID

	_, err := s.m.SendChatMessage(context.Background(), message)
	s.Require().ErrorIs(err, ErrThreadsNotSupportedForChatType)
}

func (s *MessengerThreadsSuite) TestReceivedThreadReplyDoesNotIncrementParentUnreadCount() {
	receiver := s.m
	receiver.featureFlags.Threads = true

	sender := s.newMessenger()
	sender.featureFlags.Threads = true

	receiverChat := CreateOneToOneChat("thread-unread-one-to-one-chat", &sender.identity.PublicKey, receiver.getTimesource())
	s.Require().NoError(receiver.SaveChat(receiverChat))
	_, err := receiver.Join(receiverChat)
	s.Require().NoError(err)

	senderChat := CreateOneToOneChat("thread-unread-one-to-one-chat", &receiver.identity.PublicKey, sender.getTimesource())
	s.Require().NoError(sender.SaveChat(senderChat))
	_, err = sender.Join(senderChat)
	s.Require().NoError(err)

	parentMsg := buildTestMessage(*senderChat)
	parentMsg.Text = "Parent message"
	parentMsg.ChatMessage.Text = "Parent message"

	parentResponse, err := sender.SendChatMessage(context.Background(), parentMsg)
	s.Require().NoError(err)
	s.Require().Len(parentResponse.Messages(), 1)
	parentID := parentResponse.Messages()[0].ID

	_, err = WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, msg := range response.Messages() {
			if msg.ID == parentID {
				return true
			}
		}

		return false
	}, "parent message not received")
	s.Require().NoError(err)

	_, err = receiver.MarkAllRead(context.Background(), receiverChat.ID)
	s.Require().NoError(err)
	receiverParentChat, ok := receiver.allChats.Load(receiverChat.ID)
	s.Require().True(ok)
	s.Require().Equal(uint(0), receiverParentChat.UnviewedMessagesCount)
	s.Require().Equal(uint(0), receiverParentChat.UnviewedMentionsCount)

	_, err = sender.CreateThread(senderChat.ID, parentID)
	s.Require().NoError(err)

	threadID := parentID
	threadReply := buildTestMessage(*senderChat)
	threadReply.Text = "Reply from thread"
	threadReply.ChatMessage.Text = "Reply from thread"
	threadReply.ChatMessage.ThreadId = &threadID
	threadReply.ResponseTo = parentID
	threadReply.Mentioned = true

	threadResponse, err := sender.SendChatMessage(context.Background(), threadReply)
	s.Require().NoError(err)

	var threadReplyID string
	for _, msg := range threadResponse.Messages() {
		if msg.Text == "Reply from thread" && msg.GetThreadId() == parentID {
			threadReplyID = msg.ID
			break
		}
	}
	s.Require().NotEmpty(threadReplyID)

	receiverResponse, err := WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, msg := range response.Messages() {
			if msg.ID == threadReplyID {
				s.Require().Equal(parentID, msg.GetThreadId())
				return true
			}
		}

		return false
	}, "thread reply not received")
	s.Require().NoError(err)

	receiverParentChat, ok = receiver.allChats.Load(receiverChat.ID)
	s.Require().True(ok)
	s.Require().Equal(uint(0), receiverParentChat.UnviewedMessagesCount)
	s.Require().Equal(uint(0), receiverParentChat.UnviewedMentionsCount)

	var responseChat *Chat
	for _, chat := range receiverResponse.Chats() {
		if chat.ID == receiverChat.ID {
			responseChat = chat
			break
		}
	}
	s.Require().NotNil(responseChat)
	s.Require().Equal(uint(0), responseChat.UnviewedMessagesCount)
	s.Require().Equal(uint(0), responseChat.UnviewedMentionsCount)

	var responseThread *Thread
	for _, thread := range receiverResponse.Threads() {
		if thread.ThreadID == parentID {
			responseThread = thread
			break
		}
	}
	s.Require().NotNil(responseThread)

	thread, err := receiver.persistence.ThreadByID(receiverChat.ID, parentID)
	s.Require().NoError(err)
	s.Require().Equal(parentID, thread.ThreadID)
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageIsReceivedWithThreadMetadata() {
	receiver := s.m
	sender := s.newMessenger()
	receiver.featureFlags.Threads = true
	sender.featureFlags.Threads = true
	chatID := "start-thread-from-new-message-one-to-one-chat"

	receiverChat := CreateOneToOneChat(chatID, &sender.identity.PublicKey, receiver.getTimesource())
	s.Require().NoError(receiver.SaveChat(receiverChat))
	_, err := receiver.Join(receiverChat)
	s.Require().NoError(err)

	senderChat := CreateOneToOneChat(chatID, &receiver.identity.PublicKey, sender.getTimesource())
	s.Require().NoError(sender.SaveChat(senderChat))
	_, err = sender.Join(senderChat)
	s.Require().NoError(err)

	message := buildTestMessage(*senderChat)
	message.Text = "First message in the new thread @" + receiver.myHexIdentity() + "\n" + strings.Repeat("long text ", 8)
	message.ChatMessage.Text = message.Text

	senderResponse, err := sender.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{
		Message:    message,
		ThreadName: "New thread",
	})
	s.Require().NoError(err)
	s.Require().Len(senderResponse.Messages(), 1)
	s.Require().Len(senderResponse.Threads(), 1)

	threadID := senderResponse.Threads()[0].ThreadID
	// The root and creation metadata may arrive in one batch or
	// several, and in any order, so accumulate what was observed across responses.
	var receivedRoot, receivedCreator bool
	_, err = WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, receivedMessage := range response.Messages() {
			switch receivedMessage.ID {
			case threadID:
				s.Require().Equal(message.Text, receivedMessage.Text)
				receivedRoot = true
			}
		}
		for _, receivedThread := range response.Threads() {
			if receivedThread.ThreadID == threadID && receivedThread.CreatorID == sender.selfContact.ID {
				receivedCreator = true
			}
		}
		return receivedRoot && receivedCreator
	}, "thread root and creation metadata not received")
	s.Require().NoError(err)

	thread, err := receiver.persistence.ThreadByID(receiverChat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal("New thread", thread.Name)
	s.Require().Equal(sender.selfContact.ID, thread.CreatorID)
	s.Require().False(thread.CreatorPending)
	s.Require().True(thread.Followed, "a direct mention in the initial message follows the thread")
	storedRoot, err := receiver.MessageByID(threadID)
	s.Require().NoError(err)
	s.Require().Equal(message.Text, storedRoot.Text)

	// The creator's later edits must be accepted by the receiver.
	newName := "Renamed thread"
	_, err = sender.EditThread(context.Background(), &requests.EditThread{
		ChatID:   senderChat.ID,
		ThreadID: threadID,
		Name:     &newName,
	})
	s.Require().NoError(err)
	_, err = WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, receivedThread := range response.Threads() {
			if receivedThread.ThreadID == threadID && receivedThread.Name == newName {
				return true
			}
		}
		return false
	}, "thread edit not received")
	s.Require().NoError(err)

	s.Require().Empty(storedRoot.GetThreadId())
	s.Require().Empty(storedRoot.ResponseTo)

	threadMessages, cursor, err := receiver.MessageByChatID(receiverChat.ID, threadID, "", 10)
	s.Require().NoError(err)
	s.Require().Empty(cursor)
	s.Require().Empty(threadMessages)
}

func (s *MessengerThreadsSuite) TestStartThreadFromNewMessageIsReceivedWithCompleteSummary() {
	receiver := s.m
	sender := s.newMessenger()
	sender.featureFlags.Threads = true
	receiverChat := CreateOneToOneChat("root-summary-receiver", &sender.identity.PublicKey, receiver.getTimesource())
	s.Require().NoError(receiver.SaveChat(receiverChat))
	_, err := receiver.Join(receiverChat)
	s.Require().NoError(err)
	senderChat := CreateOneToOneChat("root-summary-sender", &receiver.identity.PublicKey, sender.getTimesource())
	s.Require().NoError(sender.SaveChat(senderChat))
	_, err = sender.Join(senderChat)
	s.Require().NoError(err)

	root := buildTestMessage(*senderChat)
	root.Text = "A new thread without a mention"
	sent, err := sender.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{
		Message: root, ThreadName: "Thread title",
	})
	s.Require().NoError(err)
	s.Require().Len(sent.Threads(), 1)
	threadID := sent.Threads()[0].ThreadID

	var receivedRoot, receivedSummary bool
	_, err = WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, message := range response.Messages() {
			receivedRoot = receivedRoot || message.ID == threadID
		}
		for _, thread := range response.Threads() {
			if thread.ThreadID == threadID && thread.MessagesCount == 1 && thread.LastMessage != nil {
				s.Require().Equal("Thread title", thread.Name)
				s.Require().Equal(uint(1), thread.ParticipantsCount)
				s.Require().Equal([]string{sender.myHexIdentity()}, thread.ParticipantsPreviewIDs)
				s.Require().Equal(sender.myHexIdentity(), thread.LastMessage.From)
				s.Require().Equal(root.Text, thread.LastMessage.Text)
				s.Require().Equal(root.Timestamp, thread.LastMessage.Timestamp)
				s.Require().False(thread.Followed)
				receivedSummary = true
			}
		}
		return receivedRoot && receivedSummary
	}, "new thread root and complete summary not received")
	s.Require().NoError(err)
}

func (s *MessengerThreadsSuite) TestMarkThreadReadClearsOnlyThreadMessages() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "parent-id"
	parentMsg.Text = "Parent"
	parentMsg.ChatMessage.Text = "Parent"
	parentMsg.Seen = false
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	_, err := s.m.CreateThread(chat.ID, "parent-id")
	s.Require().NoError(err)

	threadID := "parent-id"
	unreadReply := buildTestMessage(*chat)
	unreadReply.ID = "reply-unread"
	unreadReply.Text = "Unread reply"
	unreadReply.ChatMessage.Text = "Unread reply"
	unreadReply.ChatMessage.ThreadId = &threadID
	unreadReply.ResponseTo = "parent-id"
	unreadReply.Mentioned = true
	unreadReply.Seen = false

	olderUnreadReply := buildTestMessage(*chat)
	olderUnreadReply.ID = "reply-older-unread"
	olderUnreadReply.Text = "Older unread reply"
	olderUnreadReply.ChatMessage.Text = "Older unread reply"
	olderUnreadReply.ChatMessage.ThreadId = &threadID
	olderUnreadReply.ResponseTo = "parent-id"
	olderUnreadReply.Seen = false

	s.Require().NoError(s.m.SaveMessages([]*common.Message{olderUnreadReply, unreadReply}))

	thread, err := s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint(2), thread.UnviewedMessagesCount)
	s.Require().Equal(uint(2), thread.UnviewedMentionsCount)

	response, err := s.m.MarkThreadRead(context.Background(), chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(uint(0), response.Threads()[0].UnviewedMessagesCount)
	s.Require().Equal(uint(0), response.Threads()[0].UnviewedMentionsCount)

	parentAfter, err := s.m.MessageByID("parent-id")
	s.Require().NoError(err)
	s.Require().False(parentAfter.Seen)

	replyAfter, err := s.m.MessageByID("reply-unread")
	s.Require().NoError(err)
	s.Require().True(replyAfter.Seen)

	olderReplyAfter, err := s.m.MessageByID("reply-older-unread")
	s.Require().NoError(err)
	s.Require().True(olderReplyAfter.Seen)

	thread, err = s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(olderUnreadReply.Clock, thread.ReadMessagesAtClockValue)
	s.Require().Equal(uint(0), thread.UnviewedMessagesCount)
	s.Require().Equal(uint(0), thread.UnviewedMentionsCount)
}

func (s *MessengerThreadsSuite) TestMarkThreadMessageAsUnread() {
	chat := CreatePublicChat("thread-unread", s.m.getTimesource())
	chat.UnviewedMessagesCount = 1
	s.Require().NoError(s.m.SaveChat(chat))

	threadID, otherThreadID := "0x10", "0x11"
	root := buildTestMessage(*chat)
	root.ID, root.Seen, root.Timestamp = threadID, false, 1
	otherRoot := buildTestMessage(*chat)
	otherRoot.ID, otherRoot.Seen, otherRoot.Timestamp = otherThreadID, true, 1
	older := buildTestMessage(*chat)
	older.ID, older.Seen, older.Timestamp, older.ThreadId = "0x01", false, 1, &threadID
	plain := buildTestMessage(*chat)
	plain.ID, plain.Seen, plain.Timestamp, plain.ThreadId = "0x02", true, 3, &threadID
	mention := buildTestMessage(*chat)
	mention.ID, mention.Seen, mention.Timestamp, mention.ThreadId = "0x03", true, 2, &threadID
	mention.Mentioned = true
	other := buildTestMessage(*chat)
	other.ID, other.Seen, other.Timestamp, other.ThreadId = "0x04", false, 3, &otherThreadID
	s.Require().NoError(s.m.SaveMessages([]*common.Message{root, otherRoot, older, plain, mention, other}))
	s.Require().NoError(s.m.persistence.UpsertThread(threadID, chat.ID, root.ID, "Thread"))
	s.Require().NoError(s.m.persistence.UpsertThread(otherThreadID, chat.ID, otherRoot.ID, "Other"))

	notification := &ActivityCenterNotification{
		ID: []byte{3}, Type: ActivityCenterNotificationTypeMention, ChatID: chat.ID,
		Message: mention, Timestamp: 3, UpdatedAt: 1, Read: true,
	}
	otherNotification := &ActivityCenterNotification{
		ID: []byte{4}, Type: ActivityCenterNotificationTypeMention, ChatID: chat.ID,
		Message: other, Timestamp: 3, UpdatedAt: 1, Read: true,
	}
	_, err := s.m.persistence.SaveActivityCenterNotification(notification, true)
	s.Require().NoError(err)
	_, err = s.m.persistence.SaveActivityCenterNotification(otherNotification, true)
	s.Require().NoError(err)

	_, err = s.m.persistence.ThreadWithSummaryByID(chat.ID, threadID)
	s.Require().NoError(err)
	response, err := s.m.MarkMessageAsUnread(chat.ID, plain.ID)
	s.Require().NoError(err)
	s.Require().Empty(response.GetSeenAndUnseenMessages())
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(uint(1), response.Threads()[0].UnviewedMessagesCount)
	s.Require().Zero(response.Threads()[0].UnviewedMentionsCount)
	s.Require().Empty(response.ActivityCenterNotifications())
	response, err = s.m.MarkMessageAsUnread(chat.ID, mention.ID)
	s.Require().NoError(err)
	s.Require().Equal(uint(2), response.Threads()[0].UnviewedMessagesCount)
	s.Require().Equal(uint(1), response.Threads()[0].UnviewedMentionsCount)
	s.Require().Len(response.ActivityCenterNotifications(), 1)
	s.Require().Equal(notification.ID, response.ActivityCenterNotifications()[0].ID)
	s.Require().False(response.ActivityCenterNotifications()[0].Read)
	reloadedOther, err := s.m.ActivityCenterNotification(otherNotification.ID)
	s.Require().NoError(err)
	s.Require().True(reloadedOther.Read)

	for _, entry := range []struct {
		id   string
		seen bool
	}{{root.ID, false}, {older.ID, true}, {plain.ID, false}, {mention.ID, false}, {other.ID, false}} {
		stored, err := s.m.MessageByID(entry.id)
		s.Require().NoError(err)
		s.Require().Equal(entry.seen, stored.Seen, entry.id)
	}

	response, err = s.m.MarkMessageAsUnread(chat.ID, mention.ID)
	s.Require().NoError(err)
	s.Require().Equal(uint(2), response.Threads()[0].UnviewedMessagesCount)
	storedChat, err := s.m.persistence.Chat(chat.ID)
	s.Require().NoError(err)
	s.Require().Equal(uint(1), storedChat.UnviewedMessagesCount)

	thread, err := s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint(2), thread.UnviewedMessagesCount)
	response, err = s.m.MarkThreadRead(context.Background(), chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Zero(response.Threads()[0].UnviewedMessagesCount)
	storedRoot, err := s.m.MessageByID(root.ID)
	s.Require().NoError(err)
	s.Require().False(storedRoot.Seen)

	_, err = s.m.MarkMessageAsUnread("wrong-chat", plain.ID)
	s.Require().Error(err)
	_, err = s.m.MarkMessageAsUnread(chat.ID, "missing")
	s.Require().Error(err)

	s.Require().NoError(s.m.persistence.MarkActivityCenterNotificationsRead(
		[]types.HexBytes{notification.ID}, s.m.GetCurrentTimeInMillis()))
	response, err = s.m.MarkMessageAsUnread(chat.ID, root.ID)
	s.Require().NoError(err)
	s.Require().Empty(response.Threads())
	reloadedMention, err := s.m.ActivityCenterNotification(notification.ID)
	s.Require().NoError(err)
	s.Require().True(reloadedMention.Read)
}

func (s *MessengerThreadsSuite) TestMarkThreadMessageAsUnreadOneToOne() {
	chat := CreateOneToOneChat("thread-unread-one-to-one", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	threadID := "0x20"
	root := buildTestMessage(*chat)
	root.ID, root.Seen = threadID, true
	reply := buildTestMessage(*chat)
	reply.ID, reply.Seen, reply.ThreadId = "0x21", true, &threadID
	s.Require().NoError(s.m.SaveMessages([]*common.Message{root, reply}))
	s.Require().NoError(s.m.persistence.UpsertThread(threadID, chat.ID, root.ID, "Thread"))

	response, err := s.m.MarkMessageAsUnread(chat.ID, reply.ID)
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(uint(1), response.Threads()[0].UnviewedMessagesCount)
	s.Require().Equal(uint(1), response.Threads()[0].UnviewedMentionsCount)
}

func (s *MessengerThreadsSuite) TestThreadReadWatermarkMarksOutOfOrderReplySeen() {
	chat := CreatePublicChat("thread-read-watermark", s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	threadID := "parent-id"
	s.Require().NoError(s.m.persistence.UpsertThread(threadID, chat.ID, threadID, ""))
	_, _, err := s.m.persistence.MarkThreadRead(chat.ID, threadID, 10)
	s.Require().NoError(err)

	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contact, err := contacts.BuildContactFromPublicKey(&senderKey.PublicKey)
	s.Require().NoError(err)

	state := s.m.buildMessageState()
	state.CurrentMessageState = &CurrentMessageState{
		MessageID:        "delayed-thread-reply",
		WhisperTimestamp: 10,
		Contact:          contact,
		PublicKey:        &senderKey.PublicKey,
	}

	err = s.m.HandleChatMessage(context.Background(), state, &protobuf.ChatMessage{
		ChatId:      chat.ID,
		Clock:       10,
		Timestamp:   10,
		Text:        "delayed reply",
		MessageType: protobuf.MessageType_PUBLIC_GROUP,
		ContentType: protobuf.ChatMessage_TEXT_PLAIN,
		ThreadId:    &threadID,
	}, nil, false)
	s.Require().NoError(err)
	s.Require().Len(state.Response.Messages(), 1)
	s.Require().True(state.Response.Messages()[0].Seen)
}

func (s *MessengerThreadsSuite) TestSyncThreadReadCreatesPlaceholderWithWatermark() {
	chat := CreatePublicChat("thread-read-sync", s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	threadID := "parent-id"
	state := s.m.buildMessageState()
	err := s.m.HandleSyncThreadMessagesRead(context.Background(), state, &protobuf.SyncThreadMessagesRead{
		ChatId:   chat.ID,
		ThreadId: threadID,
		Clock:    10,
	}, nil)
	s.Require().NoError(err)
	s.Require().Len(state.Response.Threads(), 1)

	thread, err := s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint64(10), thread.ReadMessagesAtClockValue)
	s.Require().Equal("", thread.Name)

	s.Require().NoError(s.m.persistence.UpsertThread(threadID, chat.ID, threadID, "Parent"))
	thread, err = s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal("Parent", thread.Name)
	s.Require().Equal(uint64(10), thread.ReadMessagesAtClockValue)

	state = s.m.buildMessageState()
	err = s.m.HandleSyncThreadMessagesRead(context.Background(), state, &protobuf.SyncThreadMessagesRead{
		ChatId:   chat.ID,
		ThreadId: threadID,
		Clock:    9,
	}, nil)
	s.Require().NoError(err)
	s.Require().Empty(state.Response.Threads())

	thread, err = s.m.persistence.ThreadByID(chat.ID, threadID)
	s.Require().NoError(err)
	s.Require().Equal(uint64(10), thread.ReadMessagesAtClockValue)
}

func (s *MessengerThreadsSuite) TestCreateThreadValidatesEmptyParams() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Missing chatID
	_, err := s.m.CreateThread("", "parent-id")
	s.Require().Error(err)
	s.Require().Contains(err.Error(), "chatID and parentMessageID are required")

	// Missing parentMessageID
	_, err = s.m.CreateThread(chat.ID, "")
	s.Require().Error(err)
	s.Require().Contains(err.Error(), "chatID and parentMessageID are required")
}

func (s *MessengerThreadsSuite) TestCreateThreadWithEmptyParentNameBackfills() {
	chat := CreateOneToOneChat("test-user", &s.m.identity.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	// Create thread for non-existent parent first (would fail in CreateThread API)
	// But test that persistence layer handles empty names correctly
	err := s.m.persistence.UpsertThread("future-parent", chat.ID, "future-parent", "")
	s.Require().NoError(err)

	// Retrieve thread
	thread, err := s.m.persistence.ThreadByID(chat.ID, "future-parent")
	s.Require().NoError(err)
	s.Require().Equal("", thread.Name)

	// Now save the parent message
	parentMsg := buildTestMessage(*chat)
	parentMsg.ID = "future-parent"
	parentMsg.Text = "Parent message arrives"
	parentMsg.ChatMessage.Text = "Parent message arrives"
	s.Require().NoError(s.m.SaveMessages([]*common.Message{parentMsg}))

	// Thread name should be updated
	thread, err = s.m.persistence.ThreadByID(chat.ID, "future-parent")
	s.Require().NoError(err)
	s.Require().Equal("Parent message arrives", thread.Name)
}

func (s *MessengerThreadsSuite) TestThreadMessagesAreReceivedAndListedWhenThreadsDisabled() {
	receiver := s.m
	receiver.featureFlags.Threads = false

	sender := s.newMessenger()
	sender.featureFlags.Threads = true

	receiverChat := CreateOneToOneChat("threads-disabled-one-to-one-chat", &sender.identity.PublicKey, receiver.getTimesource())
	s.Require().NoError(receiver.SaveChat(receiverChat))
	_, err := receiver.Join(receiverChat)
	s.Require().NoError(err)

	senderChat := CreateOneToOneChat("threads-disabled-one-to-one-chat", &receiver.identity.PublicKey, sender.getTimesource())
	s.Require().NoError(sender.SaveChat(senderChat))
	_, err = sender.Join(senderChat)
	s.Require().NoError(err)

	parentMsg := buildTestMessage(*senderChat)
	parentMsg.Text = "Parent message"
	parentMsg.ChatMessage.Text = "Parent message"

	parentResponse, err := sender.SendChatMessage(context.Background(), parentMsg)
	s.Require().NoError(err)
	s.Require().Len(parentResponse.Messages(), 1)
	parentID := parentResponse.Messages()[0].ID

	_, err = WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, msg := range response.Messages() {
			if msg.ID == parentID {
				return true
			}
		}

		return false
	}, "parent message not received")
	s.Require().NoError(err)

	_, err = sender.CreateThread(senderChat.ID, parentID)
	s.Require().NoError(err)

	threadID := parentID
	threadReply := buildTestMessage(*senderChat)
	threadReply.Text = "Reply from thread"
	threadReply.ChatMessage.Text = "Reply from thread"
	threadReply.ChatMessage.ThreadId = &threadID
	threadReply.ResponseTo = parentID

	threadResponse, err := sender.SendChatMessage(context.Background(), threadReply)
	s.Require().NoError(err)

	var threadReplyID string
	for _, msg := range threadResponse.Messages() {
		if msg.Text == "Reply from thread" && msg.GetThreadId() == parentID {
			threadReplyID = msg.ID
			break
		}
	}
	s.Require().NotEmpty(threadReplyID)

	_, err = WaitOnMessengerResponse(receiver, func(response *MessengerResponse) bool {
		for _, msg := range response.Messages() {
			if msg.ID == threadReplyID {
				s.Require().Equal(parentID, msg.GetThreadId())
				return true
			}
		}

		return false
	}, "thread reply not received")
	s.Require().NoError(err)

	messages, cursor, err := receiver.MessageByChatID(receiverChat.ID, "", "", 10)
	s.Require().NoError(err)
	s.Require().Empty(cursor)

	var foundThreadReply bool
	for _, msg := range messages {
		if msg.ID == threadReplyID {
			foundThreadReply = true
			s.Require().Equal(parentID, msg.GetThreadId())
			s.Require().Equal("Reply from thread", msg.Text)
		}
	}

	s.Require().True(foundThreadReply)
}

func (s *MessengerThreadsSuite) TestThreadCreationMetadataClaimsOnlyPendingPlaceholders() {
	creator, err := crypto.GenerateKey()
	s.Require().NoError(err)
	creatorID := contacts.ContactIDFromPublicKey(&creator.PublicKey)
	chat := CreateOneToOneChat("pending-creator", &creator.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	handle := func(metadata *protobuf.ThreadMetadata) (*MessengerResponse, error) {
		metadata.ChatId = chat.ID
		metadata.MessageType = protobuf.MessageType_ONE_TO_ONE
		state := &ReceivedMessageState{
			Response: &MessengerResponse{},
			CurrentMessageState: &CurrentMessageState{
				PublicKey:        &creator.PublicKey,
				WhisperTimestamp: metadata.Clock,
			},
		}
		err := s.m.HandleThreadMetadata(context.Background(), state, metadata, nil)
		return state.Response, err
	}

	// A reply arrived before the creation metadata.
	s.Require().NoError(s.m.persistence.UpsertPendingCreatorThread("pending", chat.ID, "pending", "Parent text"))
	response, err := handle(&protobuf.ThreadMetadata{Clock: 10, ThreadId: "pending", Name: "Created", CreatorId: creatorID})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	thread, err := s.m.persistence.ThreadByID(chat.ID, "pending")
	s.Require().NoError(err)
	s.Require().Equal(creatorID, thread.CreatorID)
	s.Require().False(thread.CreatorPending)
	s.Require().Equal("Created", thread.Name)

	// The creator can then edit the thread.
	_, err = handle(&protobuf.ThreadMetadata{Clock: 20, ThreadId: "pending", Name: "Edited"})
	s.Require().NoError(err)
	thread, err = s.m.persistence.ThreadByID(chat.ID, "pending")
	s.Require().NoError(err)
	s.Require().Equal("Edited", thread.Name)

	// Legacy creator-unknown threads are never claimed.
	s.Require().NoError(s.m.persistence.UpsertThread("legacy", chat.ID, "legacy", "Legacy"))
	response, err = handle(&protobuf.ThreadMetadata{Clock: 30, ThreadId: "legacy", Name: "Claimed", CreatorId: creatorID})
	s.Require().NoError(err)
	s.Require().Empty(response.Threads())
	thread, err = s.m.persistence.ThreadByID(chat.ID, "legacy")
	s.Require().NoError(err)
	s.Require().Empty(thread.CreatorID)
	s.Require().Equal("Legacy", thread.Name)
}

func (s *MessengerThreadsSuite) newThreadMetadataHandler() (*ecdsa.PrivateKey, *Chat, func(*protobuf.ThreadMetadata) (*MessengerResponse, error)) {
	creator, err := crypto.GenerateKey()
	s.Require().NoError(err)
	chat := CreateOneToOneChat("out-of-order-"+crypto.PubkeyToHex(&creator.PublicKey)[:10], &creator.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))

	handle := func(metadata *protobuf.ThreadMetadata) (*MessengerResponse, error) {
		metadata.ChatId = chat.ID
		metadata.MessageType = protobuf.MessageType_ONE_TO_ONE
		state := &ReceivedMessageState{
			Response: &MessengerResponse{},
			CurrentMessageState: &CurrentMessageState{
				PublicKey:        &creator.PublicKey,
				WhisperTimestamp: metadata.Clock,
			},
		}
		err := s.m.HandleThreadMetadata(context.Background(), state, metadata, nil)
		return state.Response, err
	}
	return creator, chat, handle
}

func (s *MessengerThreadsSuite) TestThreadRenameBeforeCreationKeepsLatestName() {
	creator, chat, handle := s.newThreadMetadataHandler()
	creatorID := contacts.ContactIDFromPublicKey(&creator.PublicKey)
	renamed := strings.Repeat("👩🏽‍💻", common.MaxThreadNameLengthForRenaming)

	// The rename arrives before the thread exists and is buffered.
	response, err := handle(&protobuf.ThreadMetadata{Clock: 20, ThreadId: "thread", Name: renamed})
	s.Require().NoError(err)
	s.Require().Empty(response.Threads())
	_, err = s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().ErrorIs(err, common.ErrRecordNotFound)

	response, err = handle(&protobuf.ThreadMetadata{Clock: 10, ThreadId: "thread", Name: "Created", CreatorId: creatorID})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(renamed, response.Threads()[0].Name)

	thread, err := s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal(renamed, thread.Name)
	s.Require().Equal(creatorID, thread.CreatorID)
	pending, err := s.m.persistence.PendingThreadMetadata(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Empty(pending)
}

func (s *MessengerThreadsSuite) TestThreadMetadataNameLimits() {
	creator, chat, handle := s.newThreadMetadataHandler()
	name := strings.Repeat("👩🏽‍💻", common.MaxThreadNameLengthForRenaming)
	_, err := handle(&protobuf.ThreadMetadata{
		Clock: 10, ThreadId: "thread", Name: name,
		CreatorId: contacts.ContactIDFromPublicKey(&creator.PublicKey),
	})
	s.Require().NoError(err)
	thread, err := s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal(strings.Repeat("👩🏽‍💻", common.MaxThreadNameLength), thread.Name)

	response, err := handle(&protobuf.ThreadMetadata{Clock: 20, ThreadId: "thread", Name: " \n" + name + "\t "})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	s.Require().Equal(name, response.Threads()[0].Name)

	_, err = handle(&protobuf.ThreadMetadata{Clock: 30, ThreadId: "thread", Name: name + "a"})
	s.Require().ErrorIs(err, requests.ErrEditThreadNameTooLongForRenaming)
	thread, err = s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal(name, thread.Name)
}

func (s *MessengerThreadsSuite) TestThreadCreationRetryPreservesRenameAndClock() {
	creator, chat, handle := s.newThreadMetadataHandler()
	creatorID := contacts.ContactIDFromPublicKey(&creator.PublicKey)
	name := strings.Repeat("👩🏽‍💻", common.MaxThreadNameLengthForRenaming)

	_, err := handle(&protobuf.ThreadMetadata{Clock: 10, ThreadId: "thread", Name: "Created", CreatorId: creatorID})
	s.Require().NoError(err)
	_, err = handle(&protobuf.ThreadMetadata{Clock: 20, ThreadId: "thread", Name: name})
	s.Require().NoError(err)
	_, err = handle(&protobuf.ThreadMetadata{Clock: 40, ThreadId: "thread", Name: name, CreatorId: creatorID})
	s.Require().NoError(err)
	thread, err := s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal(name, thread.Name)

	// A rename newer than the previous rename but older than the retry still wins.
	_, err = handle(&protobuf.ThreadMetadata{Clock: 30, ThreadId: "thread", Name: "Later rename"})
	s.Require().NoError(err)
	thread, err = s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal("Later rename", thread.Name)
}

func (s *MessengerThreadsSuite) TestThreadRenameOnPendingPlaceholderBeforeCreationKeepsLatestName() {
	creator, chat, handle := s.newThreadMetadataHandler()
	creatorID := contacts.ContactIDFromPublicKey(&creator.PublicKey)

	// A reply created the placeholder, so the creator is not known yet.
	s.Require().NoError(s.m.persistence.UpsertPendingCreatorThread("thread", chat.ID, "thread", "Parent text"))
	_, err := handle(&protobuf.ThreadMetadata{Clock: 20, ThreadId: "thread", Name: "Renamed"})
	s.Require().NoError(err)
	thread, err := s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal("Parent text", thread.Name)

	response, err := handle(&protobuf.ThreadMetadata{Clock: 10, ThreadId: "thread", Name: "Created", CreatorId: creatorID})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	thread, err = s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal("Renamed", thread.Name)
	s.Require().Equal(creatorID, thread.CreatorID)
	s.Require().False(thread.CreatorPending)
}

func (s *MessengerThreadsSuite) TestPendingThreadRenamesDiscardStaleAndUnauthorized() {
	creator, chat, handle := s.newThreadMetadataHandler()
	creatorID := contacts.ContactIDFromPublicKey(&creator.PublicKey)

	// Stale: older than the creation metadata.
	_, err := handle(&protobuf.ThreadMetadata{Clock: 5, ThreadId: "thread", Name: "Stale"})
	s.Require().NoError(err)
	// Unauthorized: in a one-to-one chat only the creator may rename.
	s.savePendingThreadMetadata(&PendingThreadMetadata{
		ChatID: chat.ID, ThreadID: "thread", SignerPubKey: crypto.CompressPubkey(&s.m.identity.PublicKey),
		Name: "Unauthorized", Clock: 30,
	})
	pending, err := s.m.persistence.PendingThreadMetadata(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Len(pending, 2)

	response, err := handle(&protobuf.ThreadMetadata{Clock: 10, ThreadId: "thread", Name: "Created", CreatorId: creatorID})
	s.Require().NoError(err)
	s.Require().Len(response.Threads(), 1)
	thread, err := s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal("Created", thread.Name)
	pending, err = s.m.persistence.PendingThreadMetadata(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Empty(pending)
}

func (s *MessengerThreadsSuite) TestPendingThreadRenamesApplyOnlyValidEntries() {
	creator, chat, handle := s.newThreadMetadataHandler()
	creatorID := contacts.ContactIDFromPublicKey(&creator.PublicKey)

	_, err := handle(&protobuf.ThreadMetadata{Clock: 20, ThreadId: "thread", Name: "Valid"})
	s.Require().NoError(err)
	s.savePendingThreadMetadata(&PendingThreadMetadata{
		ChatID: chat.ID, ThreadID: "thread", SignerPubKey: crypto.CompressPubkey(&s.m.identity.PublicKey),
		Name: "Unauthorized", Clock: 40,
	})
	other, err := crypto.GenerateKey()
	s.Require().NoError(err)
	s.savePendingThreadMetadata(&PendingThreadMetadata{
		ChatID: chat.ID, ThreadID: "thread", SignerPubKey: crypto.CompressPubkey(&other.PublicKey),
		Name: "Stale", Clock: 10,
	})

	_, err = handle(&protobuf.ThreadMetadata{Clock: 15, ThreadId: "thread", Name: "Created", CreatorId: creatorID})
	s.Require().NoError(err)
	thread, err := s.m.persistence.ThreadByID(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Equal("Valid", thread.Name)
	pending, err := s.m.persistence.PendingThreadMetadata(chat.ID, "thread")
	s.Require().NoError(err)
	s.Require().Empty(pending)
}

func (s *MessengerThreadsSuite) savePendingThreadMetadata(pending *PendingThreadMetadata) {
	pending.ReceivedAt = s.m.getTimesource().GetCurrentTime()
	stored, err := s.m.persistence.SavePendingThreadMetadata(pending, PendingThreadMetadataLimits{
		MaxPerSigner: maxPendingThreadMetadataPerSigner,
		MaxPerChat:   maxPendingThreadMetadataPerChat,
	})
	s.Require().NoError(err)
	s.Require().True(stored)
}

func (s *MessengerThreadsSuite) TestPendingThreadRenamesForUnknownThreadsAreBounded() {
	_, chat, handle := s.newThreadMetadataHandler()

	for i := 0; i < maxPendingThreadMetadataPerSigner+5; i++ {
		_, err := handle(&protobuf.ThreadMetadata{Clock: uint64(20 + i), ThreadId: fmt.Sprintf("unknown-%d", i), Name: "Spam"})
		s.Require().NoError(err)
	}

	var count int
	s.Require().NoError(s.m.persistence.db.QueryRow(
		`SELECT COUNT(*) FROM pending_thread_metadata WHERE chat_id = ?`, chat.ID,
	).Scan(&count))
	s.Require().Equal(maxPendingThreadMetadataPerSigner, count)

	// A dropped rename for an unknown thread is not buffered.
	pending, err := s.m.persistence.PendingThreadMetadata(chat.ID, fmt.Sprintf("unknown-%d", maxPendingThreadMetadataPerSigner))
	s.Require().NoError(err)
	s.Require().Empty(pending)

	// Renames for an already buffered thread still update at the quota.
	_, err = handle(&protobuf.ThreadMetadata{Clock: 100, ThreadId: "unknown-0", Name: "Updated"})
	s.Require().NoError(err)
	pending, err = s.m.persistence.PendingThreadMetadata(chat.ID, "unknown-0")
	s.Require().NoError(err)
	s.Require().Len(pending, 1)
	s.Require().Equal("Updated", pending[0].Name)
}

func (s *MessengerThreadsSuite) TestMutedThreadPreservesMentionAndReplyActivity() {
	chat := &Chat{ID: "muted-thread-group", ChatType: ChatTypePrivateGroupChat, Active: true}
	s.Require().NoError(s.m.SaveChat(chat))
	s.Require().NoError(s.m.persistence.UpsertThread("thread", chat.ID, "parent", "Thread"))
	_, err := s.m.MuteChat(&requests.MuteChat{ChatID: chat.ID, ThreadID: "thread", MutedType: MuteTillUnmuted})
	s.Require().NoError(err)
	threadID := "thread"
	for i, kind := range []string{"ordinary", "mention", "reply", "reply-to-other"} {
		message := buildTestMessage(*chat)
		message.ID = fmt.Sprintf("0x%064x", i+1)
		message.New = true
		message.Mentioned = kind == "mention"
		message.ChatMessage.ThreadId = &threadID
		var responseTo *common.Message
		if kind == "reply" || kind == "reply-to-other" {
			responseTo = &common.Message{From: "other"}
			if kind == "reply" {
				responseTo.From = crypto.PubkeyToHex(&s.m.identity.PublicKey)
			}
		}
		state := &ReceivedMessageState{AllChats: s.m.allChats, Response: &MessengerResponse{}}
		s.Require().NoError(state.addNewActivityCenterNotification(s.m.identity.PublicKey, s.m, message, responseTo), kind)
		if kind == "mention" || kind == "reply" {
			s.Require().Len(state.Response.ActivityCenterNotifications(), 1, kind)
			expected := ActivityCenterNotificationTypeMention
			if kind == "reply" {
				expected = ActivityCenterNotificationTypeReply
			}
			s.Require().Equal(expected, state.Response.ActivityCenterNotifications()[0].Type)
		} else {
			s.Require().Empty(state.Response.ActivityCenterNotifications(), kind)
		}
	}
}

func (s *MessengerThreadsSuite) TestThreadAlbumPartialSendRetainsCreatedThread() {
	chat := s.createJoinedOneToOneThreadChat()
	_, err := s.m.persistence.db.Exec(`CREATE TRIGGER fail_album_siblings BEFORE INSERT ON user_messages
		WHEN NEW.album_id <> '' AND NOT NEW.starts_thread
		BEGIN SELECT RAISE(ABORT, 'image save failed'); END`)
	s.Require().NoError(err)

	message := buildTestMessage(*chat)
	response, err := s.m.StartThreadFromNewMessage(context.Background(), &requests.StartThreadFromNewMessage{
		Message: message, ThreadName: "Photos",
		ImagePaths: []string{"../images/testdata/status.png", "../images/testdata/elephant.jpg"},
	})
	s.Require().NoError(err)
	s.Require().Equal(1, response.ThreadAlbumFailedImages)
	s.Require().Len(response.Threads(), 1)
	s.Require().Len(response.Messages(), 1)
	root := response.Messages()[0]
	s.Require().True(root.GetStartsThread())
	s.Require().Equal(root.ID, response.Threads()[0].ThreadID)
	stored, err := s.m.persistence.MessageByID(root.ID)
	s.Require().NoError(err)
	s.Require().True(stored.GetStartsThread())
}

func (s *MessengerThreadsSuite) TestPlainSendClearsStartsThread() {
	chat := s.createJoinedOneToOneThreadChat()
	message := buildTestMessage(*chat)
	message.StartsThread = true
	response, err := s.m.SendChatMessage(context.Background(), message)
	s.Require().NoError(err)
	s.Require().Len(response.Messages(), 1)
	s.Require().False(response.Messages()[0].GetStartsThread())
}

func (s *MessengerThreadsSuite) TestThreadHistoryRetainsRepliesOnRootFailure() {
	chat := s.createJoinedOneToOneThreadChat()
	root := buildTestMessage(*chat)
	root.ID, root.Clock = "root", 1
	reply := buildTestMessage(*chat)
	reply.ID, reply.Clock, reply.ThreadId = "reply", 2, &root.ID
	s.Require().NoError(s.m.SaveMessages([]*common.Message{root, reply}))
	s.Require().NoError(s.m.persistence.UpsertThread(root.ID, chat.ID, root.ID, "Photos"))
	_, err := s.m.persistence.db.Exec("UPDATE user_messages SET mentions = ? WHERE id = ?", []byte("{"), root.ID)
	s.Require().NoError(err)
	for _, failMetadata := range []bool{false, true} {
		if failMetadata {
			_, err := s.m.persistence.db.Exec("ALTER TABLE threads RENAME COLUMN name TO broken_name")
			s.Require().NoError(err)
		}
		replies, roots, cursor, err := s.m.ChatMessagesPage(chat.ID, root.ID, "", 1)
		s.Require().NoError(err)
		s.Require().Len(replies, 1)
		s.Require().Equal(reply.ID, replies[0].ID)
		s.Require().Empty(roots)
		s.Require().Empty(cursor)
	}
}

func (s *MessengerThreadsSuite) TestAlbumEnrichmentFailurePreservesOtherThreadSummaries() {
	chat := s.createJoinedOneToOneThreadChat()
	root := buildTestMessage(*chat)
	root.ID, root.Clock, root.StartsThread = "root", 1, true
	root.ContentType = protobuf.ChatMessage_IMAGE
	root.Payload = &protobuf.ChatMessage_Image{Image: &protobuf.ImageMessage{AlbumId: "album", AlbumImagesCount: 2}}
	sibling := buildTestMessage(*chat)
	sibling.ID, sibling.Clock, sibling.ContentType = "sibling", 3, protobuf.ChatMessage_IMAGE
	sibling.Payload = root.Payload
	ordinary := buildTestMessage(*chat)
	ordinary.ID, ordinary.Clock = "ordinary", 4
	// Pagination decodes one extra row to compute its cursor.
	boundary := buildTestMessage(*chat)
	boundary.ID, boundary.Clock = "boundary", 2
	s.Require().NoError(s.m.SaveMessages([]*common.Message{root, boundary, sibling, ordinary}))
	s.Require().NoError(s.m.persistence.UpsertThread(root.ID, chat.ID, root.ID, "Photos"))
	s.Require().NoError(s.m.persistence.UpsertThread(ordinary.ID, chat.ID, ordinary.ID, "Ordinary"))
	_, err := s.m.persistence.db.Exec("UPDATE user_messages SET mentions = ? WHERE id = ?", []byte("{"), root.ID)
	s.Require().NoError(err)

	page, err := s.m.MessagesWithThreadSummaries(chat.ID, "", 2, 6)
	s.Require().NoError(err)
	s.Require().NotEmpty(page.ThreadSummariesError)
	s.Require().Len(page.Messages, 2)
	s.Require().NotEmpty(page.Cursor)
	s.Require().Len(page.Threads, 1)
	s.Require().Equal(ordinary.ID, page.Threads[0].ParentMessageID)
}

func (s *MessengerThreadsSuite) TestExistingAlbumRootHistoryAndDeletion() {
	chat := s.createJoinedOneToOneThreadChat()
	root := buildTestMessage(*chat)
	root.ID, root.Clock, root.ContentType = "root", 1, protobuf.ChatMessage_IMAGE
	root.Payload = &protobuf.ChatMessage_Image{Image: &protobuf.ImageMessage{AlbumId: "album", AlbumImagesCount: 2}}
	sibling := buildTestMessage(*chat)
	sibling.ID, sibling.Clock, sibling.ContentType = "sibling", 2, protobuf.ChatMessage_IMAGE
	sibling.Payload = root.Payload
	s.Require().NoError(s.m.SaveMessages([]*common.Message{root, sibling}))
	_, err := s.m.CreateThread(chat.ID, root.ID)
	s.Require().NoError(err)

	_, roots, _, err := s.m.ChatMessagesPage(chat.ID, root.ID, "", 10)
	s.Require().NoError(err)
	s.Require().Len(roots, 2)
	s.Require().Equal(root.ID, roots[0].ID)
	s.Require().Equal(sibling.ID, roots[1].ID)
	_, err = s.m.persistence.SoftDeleteThread(chat.ID, root.ID, 20, s.m.myHexIdentity(), 20)
	s.Require().NoError(err)
	_, roots, _, err = s.m.ChatMessagesPage(chat.ID, root.ID, "", 10)
	s.Require().NoError(err)
	s.Require().Empty(roots)
	messages, _, err := s.m.MessageByChatID(chat.ID, "", "", 10)
	s.Require().NoError(err)
	s.Require().Len(messages, 2)
}
