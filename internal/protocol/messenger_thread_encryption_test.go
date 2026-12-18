package protocol

import (
	"context"
	"sync"
	"testing"

	"github.com/golang/protobuf/proto"
	"github.com/stretchr/testify/suite"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
)

// Thread messages travel in their parent chat, so they must be sent with the
// same encryption as an ordinary message in that chat.
type MessengerThreadEncryptionSuite struct {
	CommunitiesMessengerTestSuiteBase
}

func TestMessengerThreadEncryptionSuite(t *testing.T) {
	suite.Run(t, new(MessengerThreadEncryptionSuite))
}

type dispatchRecorder struct {
	mu       sync.Mutex
	messages []common.RawMessage
}

func recordDispatches(m *Messenger) *dispatchRecorder {
	recorder := &dispatchRecorder{}
	m.dispatchMessageTestCallback = func(rawMessage common.RawMessage) {
		recorder.mu.Lock()
		defer recorder.mu.Unlock()
		recorder.messages = append(recorder.messages, rawMessage)
	}
	return recorder
}

func (r *dispatchRecorder) byID(id string) (common.RawMessage, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rawMessage := range r.messages {
		if rawMessage.ID == id {
			return rawMessage, true
		}
	}
	return common.RawMessage{}, false
}

func (r *dispatchRecorder) byType(messageType protobuf.ApplicationMetadataMessage_Type) []common.RawMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	var found []common.RawMessage
	for _, rawMessage := range r.messages {
		if rawMessage.MessageType == messageType {
			found = append(found, rawMessage)
		}
	}
	return found
}

// send sends text to chat, as a reply in threadID when it is set, and returns
// the message ID and the message as it was dispatched.
func (s *MessengerThreadEncryptionSuite) send(m *Messenger, recorder *dispatchRecorder, chat *Chat, text, threadID string) (string, common.RawMessage) {
	message := buildTestMessage(*chat)
	message.Text = text
	if threadID != "" {
		message.ThreadId = &threadID
	}
	response, err := m.SendChatMessage(context.Background(), message)
	s.Require().NoError(err)

	var id string
	for _, sent := range response.Messages() {
		if sent.Text == text {
			id = sent.ID
		}
	}
	s.Require().NotEmpty(id, "sent message %q not in the response", text)
	rawMessage, ok := recorder.byID(id)
	s.Require().True(ok, "message %q was not dispatched", text)
	return id, rawMessage
}

func (s *MessengerThreadEncryptionSuite) TestCommunityChannelThreadMessagesUseChannelEncryption() {
	owner := s.newMessenger(alicePassword, []string{aliceAccountAddress})
	owner.featureFlags.Threads = true
	community, chat := createEncryptedCommunity(&s.Suite, owner)
	s.Require().True(community.ChannelEncrypted(chat.CommunityChatID()))
	recorder := recordDispatches(owner)

	rootID, root := s.send(owner, recorder, chat, "ordinary channel message", "")
	_, firstReply := s.send(owner, recorder, chat, "first thread reply", rootID)
	_, laterReply := s.send(owner, recorder, chat, "later thread reply", rootID)

	// An ordinary message in a gated channel goes out under the channel's hash ratchet.
	s.Require().Equal(protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, root.MessageType)
	s.Require().Equal([]byte(chat.ID), root.HashRatchetGroupID)
	s.Require().False(root.SkipEncryptionLayer)

	for _, reply := range []common.RawMessage{firstReply, laterReply} {
		var chatMessage protobuf.ChatMessage
		s.Require().NoError(proto.Unmarshal(reply.Payload, &chatMessage))
		s.Require().Equal(rootID, chatMessage.GetThreadId())

		s.Require().Equal(root.MessageType, reply.MessageType)
		s.Require().Equal(root.HashRatchetGroupID, reply.HashRatchetGroupID)
		s.Require().Equal(root.CommunityID, reply.CommunityID)
		s.Require().Equal(root.CommunityKeyExMsgType, reply.CommunityKeyExMsgType)
		s.Require().False(reply.SkipEncryptionLayer)
		s.Require().Equal(root.ContentTopic, reply.ContentTopic)
		s.Require().Equal(root.PubsubTopic, reply.PubsubTopic)
	}

	// The first reply creates the thread; its metadata carries the thread name.
	metadata := recorder.byType(protobuf.ApplicationMetadataMessage_THREAD_METADATA)
	s.Require().Len(metadata, 1)
	s.Require().Equal(root.HashRatchetGroupID, metadata[0].HashRatchetGroupID)
	s.Require().Equal(root.CommunityID, metadata[0].CommunityID)
	s.Require().False(metadata[0].SkipEncryptionLayer)
}

func (s *MessengerThreadEncryptionSuite) TestGroupChatThreadMessagesUseGroupEncryption() {
	sender := s.newMessenger(alicePassword, []string{aliceAccountAddress})
	member := s.newMessenger(bobPassword, []string{bobAddress})
	sender.featureFlags.Threads = true
	s.Require().NoError(makeMutualContact(sender, &member.identity.PublicKey))
	response, err := sender.CreateGroupChatWithMembers(context.Background(), "Thread encryption", []string{member.myHexIdentity()})
	s.Require().NoError(err)
	chat := response.Chats()[0]
	recorder := recordDispatches(sender)

	rootID, root := s.send(sender, recorder, chat, "ordinary group message", "")
	_, firstReply := s.send(sender, recorder, chat, "first thread reply", rootID)
	_, laterReply := s.send(sender, recorder, chat, "later thread reply", rootID)

	recipients := func(rawMessage common.RawMessage) []string {
		keys := make([]string, 0, len(rawMessage.Recipients))
		for _, recipient := range rawMessage.Recipients {
			keys = append(keys, crypto.PubkeyToHex(recipient))
		}
		return keys
	}

	// An ordinary group message is wrapped and sent to each member over the private channel.
	s.Require().Equal(protobuf.ApplicationMetadataMessage_MEMBERSHIP_UPDATE_MESSAGE, root.MessageType)
	s.Require().Contains(recipients(root), member.myHexIdentity())
	s.Require().False(root.SkipEncryptionLayer)

	for _, reply := range []common.RawMessage{firstReply, laterReply} {
		var update protobuf.MembershipUpdateMessage
		s.Require().NoError(proto.Unmarshal(reply.Payload, &update))
		s.Require().Equal(rootID, update.GetMessage().GetThreadId())

		s.Require().Equal(root.MessageType, reply.MessageType)
		s.Require().ElementsMatch(recipients(root), recipients(reply))
		s.Require().False(reply.SkipEncryptionLayer)
		s.Require().Equal(root.SendOnPersonalTopic, reply.SendOnPersonalTopic)
		s.Require().Equal(root.HashRatchetGroupID, reply.HashRatchetGroupID)
		s.Require().Equal(root.CommunityKeyExMsgType, reply.CommunityKeyExMsgType)
	}

	metadata := recorder.byType(protobuf.ApplicationMetadataMessage_THREAD_METADATA)
	s.Require().Len(metadata, 1)
	s.Require().ElementsMatch(recipients(root), recipients(metadata[0]))
	s.Require().False(metadata[0].SkipEncryptionLayer)
	s.Require().Equal(root.SendOnPersonalTopic, metadata[0].SendOnPersonalTopic)
}
