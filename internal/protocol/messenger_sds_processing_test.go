package protocol

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"testing"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/waku-org/sds-go-bindings/sds"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/communities"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	v1protocol "github.com/status-im/status-go/internal/protocol/v1"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability"
	"github.com/status-im/status-go/pkg/messaging/layers/transport"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

func TestMessengerSDSProcessingSuite(t *testing.T) {
	suite.Run(t, new(MessengerSDSProcessingSuite))
}

type MessengerSDSProcessingSuite struct {
	MessengerBaseTestSuite
}

type messengerSDSAuthorizerFunc func(sds.AuthorizationMessage) (bool, error)

func (f messengerSDSAuthorizerFunc) Authorize(message sds.AuthorizationMessage) (bool, error) {
	return f(message)
}

func (s *MessengerSDSProcessingSuite) sdsCommunity() (*communities.Community, *Chat) {
	response, err := s.m.CreateCommunity(&requests.CreateCommunity{
		Membership: protobuf.CommunityPermissions_AUTO_ACCEPT,
		Name:       "SDS community", Color: "#ffffff", Description: "SDS authorization",
	}, true)
	s.Require().NoError(err)
	s.Require().Len(response.Chats(), 1)
	return response.Communities()[0], response.Chats()[0]
}

func (s *MessengerSDSProcessingSuite) sdsApplication(message proto.Message, messageType protobuf.ApplicationMetadataMessage_Type, key *ecdsa.PrivateKey) []byte {
	body, err := proto.Marshal(message)
	s.Require().NoError(err)
	application, err := v1protocol.WrapIntoAppLayerMessage(body, messageType, key)
	s.Require().NoError(err)
	return application
}

func (s *MessengerSDSProcessingSuite) TestSDSAuthorizationRefreshesCachedCommunityState() {
	community, chat := s.sdsCommunity()
	_, err := community.UpsertTokenPermission(&protobuf.CommunityTokenPermission{
		Id: "posting", Type: protobuf.CommunityTokenPermission_CAN_VIEW_AND_POST_CHANNEL,
		ChatIds: []string{chat.ID},
	})
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	member, err := crypto.GenerateKey()
	s.Require().NoError(err)
	authorizer := communitySDSAuthorizer{messenger: s.m}
	sync := sds.AuthorizationMessage{
		ChannelID:            community.IDString(),
		AuthorizationContext: crypto.FromECDSAPub(&member.PublicKey),
	}
	post := sync
	post.Content = s.sdsApplication(&protobuf.ChatMessage{
		ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT,
	}, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, member)

	check := func(message sds.AuthorizationMessage, want bool) {
		allowed, err := authorizer.Authorize(message)
		s.Require().NoError(err)
		s.Require().Equal(want, allowed)
	}
	check(sync, false)

	_, err = community.AddMember(&member.PublicKey, nil, 0)
	s.Require().NoError(err)
	_, err = community.AddMemberToChat(chat.CommunityChatID(), &member.PublicKey, nil, protobuf.CommunityMember_CHANNEL_ROLE_POSTER)
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	check(sync, true)
	check(post, true)

	_, err = community.AddMemberToChat(chat.CommunityChatID(), &member.PublicKey, nil, protobuf.CommunityMember_CHANNEL_ROLE_VIEWER)
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	check(post, false)
	check(sync, true)

	_, err = community.BanUserFromCommunity(&member.PublicKey, &protobuf.CommunityBanInfo{})
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	check(sync, false)
}

func (s *MessengerSDSProcessingSuite) TestSDSCommunityPostingPermissions() {
	community, chat := s.sdsCommunity()
	_, err := community.UpsertTokenPermission(&protobuf.CommunityTokenPermission{
		Id: "posting", Type: protobuf.CommunityTokenPermission_CAN_VIEW_AND_POST_CHANNEL,
		ChatIds: []string{chat.ID},
	})
	s.Require().NoError(err)
	viewer, err := crypto.GenerateKey()
	s.Require().NoError(err)
	member, err := crypto.GenerateKey()
	s.Require().NoError(err)
	banned, err := crypto.GenerateKey()
	s.Require().NoError(err)
	outsider, err := crypto.GenerateKey()
	s.Require().NoError(err)
	for _, key := range []*ecdsa.PrivateKey{viewer, member, banned} {
		_, err = community.AddMember(&key.PublicKey, nil, 0)
		s.Require().NoError(err)
		role := protobuf.CommunityMember_CHANNEL_ROLE_POSTER
		if key == viewer {
			role = protobuf.CommunityMember_CHANNEL_ROLE_VIEWER
		}
		_, err = community.AddMemberToChat(chat.CommunityChatID(), &key.PublicKey, nil, role)
		s.Require().NoError(err)
	}
	community.Description().Chats[chat.CommunityChatID()].ViewersCanPostReactions = true
	_, err = community.BanUserFromCommunity(&banned.PublicKey, &protobuf.CommunityBanInfo{})
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	channelID := reliability.BuildChannelID(community.IDString())
	authorizer := communitySDSAuthorizer{messenger: s.m}
	for _, message := range []struct {
		kind protobuf.ApplicationMetadataMessage_Type
		body proto.Message
	}{
		{protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, &protobuf.ChatMessage{ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT}},
		{protobuf.ApplicationMetadataMessage_EMOJI_REACTION, &protobuf.EmojiReaction{ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT}},
		{protobuf.ApplicationMetadataMessage_PIN_MESSAGE, &protobuf.PinMessage{ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT}},
		{protobuf.ApplicationMetadataMessage_EDIT_MESSAGE, &protobuf.EditMessage{ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT}},
		{protobuf.ApplicationMetadataMessage_DELETE_MESSAGE, &protobuf.DeleteMessage{ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT}},
		{protobuf.ApplicationMetadataMessage_THREAD_METADATA, &protobuf.ThreadMetadata{ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT}},
		{protobuf.ApplicationMetadataMessage_DELETE_THREAD, &protobuf.DeleteThread{ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT}},
	} {
		for _, sender := range []struct {
			name    string
			key     *ecdsa.PrivateKey
			allowed bool
		}{
			{"owner", s.m.identity, true},
			{"poster", member, message.kind != protobuf.ApplicationMetadataMessage_PIN_MESSAGE},
			{"non-member", outsider, false},
			{"banned", banned, false},
			{"viewer", viewer, message.kind == protobuf.ApplicationMetadataMessage_EMOJI_REACTION || message.kind == protobuf.ApplicationMetadataMessage_THREAD_METADATA || message.kind == protobuf.ApplicationMetadataMessage_DELETE_THREAD},
		} {
			s.Run(message.kind.String()+"/"+sender.name, func() {
				allowed, err := authorizer.Authorize(sds.AuthorizationMessage{
					ChannelID: channelID,
					Content:   s.sdsApplication(message.body, message.kind, sender.key),
					// The transport signer may relay a message, but the
					// application signer determines its posting permission.
					AuthorizationContext: crypto.FromECDSAPub(&viewer.PublicKey),
					SenderID:             crypto.PubkeyToHex(&member.PublicKey),
				})
				s.Require().NoError(err)
				s.Require().Equal(sender.allowed, allowed)
			})
		}
	}
	application := s.sdsApplication(&protobuf.ChatMessage{
		ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT,
	}, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, member)
	allowed, err := authorizer.Authorize(sds.AuthorizationMessage{ChannelID: "wrong-channel", Content: application})
	s.Require().NoError(err)
	s.Require().False(allowed)
	allowed, err = authorizer.Authorize(sds.AuthorizationMessage{ChannelID: channelID, Content: s.sdsApplication(
		&protobuf.ContactUpdate{}, protobuf.ApplicationMetadataMessage_CONTACT_UPDATE, member,
	)})
	s.Require().NoError(err)
	s.Require().False(allowed, "a different application type must not bypass the community gate")
	allowed, err = authorizer.Authorize(sds.AuthorizationMessage{ChannelID: channelID, Content: s.sdsApplication(
		&protobuf.ChatMessage{ChatId: chat.ID, MessageType: protobuf.MessageType_PUBLIC_GROUP},
		protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, member,
	)})
	s.Require().NoError(err)
	s.Require().False(allowed, "a non-community message type must not bypass the community gate")
	allowed, err = authorizer.Authorize(sds.AuthorizationMessage{
		ChannelID: channelID, Content: application,
		AuthorizationContext: crypto.FromECDSAPub(&viewer.PublicKey),
		SenderID:             crypto.PubkeyToHex(&member.PublicKey),
	})
	s.Require().NoError(err)
	s.Require().True(allowed, "a community member can relay another member's signed message")
	allowed, err = authorizer.Authorize(sds.AuthorizationMessage{
		ChannelID: channelID, Content: application,
		AuthorizationContext: crypto.FromECDSAPub(&outsider.PublicKey),
		SenderID:             crypto.PubkeyToHex(&member.PublicKey),
	})
	s.Require().NoError(err)
	s.Require().False(allowed, "untrusted SDS sender metadata cannot authorize a non-member transport sender")
	envelope, err := protobuf.Unmarshal(application)
	s.Require().NoError(err)
	envelope.Signature = nil
	unsigned, err := proto.Marshal(envelope)
	s.Require().NoError(err)
	allowed, err = authorizer.Authorize(sds.AuthorizationMessage{ChannelID: channelID, Content: unsigned})
	s.Require().NoError(err)
	s.Require().False(allowed)
	envelope.Signature = []byte{1}
	invalidSignature, err := proto.Marshal(envelope)
	s.Require().NoError(err)
	allowed, err = authorizer.Authorize(sds.AuthorizationMessage{ChannelID: channelID, Content: invalidSignature})
	s.Require().NoError(err)
	s.Require().False(allowed)
	allowed, err = authorizer.Authorize(sds.AuthorizationMessage{ChannelID: channelID, Content: []byte{0xff}})
	s.Require().NoError(err)
	s.Require().False(allowed)
}

func (s *MessengerSDSProcessingSuite) TestSDSUnauthorizedMetadataDoesNotChangeState() {
	community, chat := s.sdsCommunity()
	poster, err := crypto.GenerateKey()
	s.Require().NoError(err)
	_, err = community.AddMember(&poster.PublicKey, nil, 0)
	s.Require().NoError(err)
	_, err = community.AddMemberToChat(chat.CommunityChatID(), &poster.PublicKey, nil, protobuf.CommunityMember_CHANNEL_ROLE_POSTER)
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	channelID := reliability.BuildChannelID(community.IDString())
	message := common.NewMessage()
	message.ChatId = chat.ID
	message.Text = "pending acknowledgement"
	message.ContentType = protobuf.ChatMessage_TEXT_PLAIN
	_, err = s.m.SendChatMessage(context.Background(), message)
	s.Require().NoError(err)
	persistence := reliability.NewSQLitePersistence(s.m.database)
	before, err := persistence.LoadChannel(channelID)
	s.Require().NoError(err)
	s.Require().NotEmpty(before.MessageHistory)

	attacker, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(attacker.Cleanup()) })
	_, err = attacker.UnwrapReceivedMessage(before.MessageHistory[0])
	s.Require().NoError(err)
	_, err = attacker.WrapOutgoingMessage([]byte("fake dependency"), "fake-dependency", channelID)
	s.Require().NoError(err)
	application := s.sdsApplication(&protobuf.ChatMessage{
		ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT, Text: "unauthorized",
	}, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, poster)
	id := cryptotypes.EncodeHex(crypto.Keccak256(application))
	wrapped, err := attacker.WrapOutgoingMessage(application, sds.MessageID(id), channelID)
	s.Require().NoError(err)
	attackerKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	hash := crypto.Keccak256(wrapped)
	response, err := s.m.messaging.HandleReceivedMessages(&messagingtypes.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&attackerKey.PublicKey), Hash: hash, Payload: wrapped,
	})
	s.Require().NoError(err)
	s.Require().Empty(response.Messages)
	s.Require().Equal([][]byte{hash}, response.ConsumedEnvelopeHashes)
	s.Require().Equal([][]byte{hash}, response.RejectedEnvelopeHashes)
	after, err := persistence.LoadChannel(channelID)
	s.Require().NoError(err)
	s.Require().Equal(before, after, "rejected history and acknowledgement metadata must not reach SDS")
	store := reliability.NewSQLiteRetrievalHintPersistence(s.m.database)
	received, err := store.IsSDSMessageReceived(channelID, id)
	s.Require().NoError(err)
	s.Require().False(received)

	filter := messagingtypes.NewChatFilter(&messagingtypes.ChatFilterConfig{ChatID: chat.ID})
	_, err = s.m.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
		*filter: {{Sig: crypto.FromECDSAPub(&attackerKey.PublicKey), Hash: hash, Payload: wrapped}},
	}, false, false)
	s.Require().NoError(err)
	cache := transport.NewSQLiteProcessedMessageIDsCachePersistence(s.m.database)
	processed, err := cache.Hits([]string{cryptotypes.EncodeHex(hash)})
	s.Require().NoError(err)
	s.Require().True(processed[cryptotypes.EncodeHex(hash)], "rejected envelope must be deduplicated")
	dependencyHits, err := cache.DependencyHits([]string{cryptotypes.EncodeHex(hash)})
	s.Require().NoError(err)
	s.Require().Empty(dependencyHits, "rejected envelope must not count as dependency evidence")
}

func (s *MessengerSDSProcessingSuite) TestSDSCommunityChatRetriesWhenLoaded() {
	community, chat := s.sdsCommunity()
	channelID := reliability.BuildChannelID(community.IDString())
	now := time.Now()
	application := s.sdsApplication(&protobuf.ChatMessage{
		ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT,
		Text: "retry after authorization loads", Clock: uint64(now.UnixMilli()), Timestamp: uint64(now.UnixMilli()),
		ContentType: protobuf.ChatMessage_TEXT_PLAIN,
	}, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, s.m.identity)
	messageID := cryptotypes.EncodeHex(crypto.Keccak256(application))
	sender, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	wrapped, err := sender.WrapOutgoingMessage(application, sds.MessageID(messageID), channelID)
	s.Require().NoError(err)
	s.Require().NoError(sender.Cleanup())

	s.m.allChats.Delete(chat.ID)
	hash := crypto.Keccak256(wrapped)
	received := &messagingtypes.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&s.m.identity.PublicKey), Timestamp: uint32(now.Unix()), Hash: hash, Payload: wrapped,
	}
	filter := messagingtypes.NewChatFilter(&messagingtypes.ChatFilterConfig{ChatID: chat.ID})
	input := map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
		*filter: {received},
	}

	_, err = s.m.handleRetrievedMessages(input, false, false)
	s.Require().NoError(err)
	s.Require().Len(s.m.sdsValidationRetries, 1)

	s.m.allChats.Store(chat.ID, chat)
	response, err := s.m.handleRetrievedMessages(nil, false, false)
	s.Require().NoError(err)
	s.Require().Empty(response.Messages())
	s.Require().Len(s.m.sdsValidationRetries, 1)

	response, err = s.m.handleRetrievedMessagesWithSDSRetries(nil, false, false, true)
	s.Require().NoError(err)
	s.Require().Len(response.Messages(), 1)
	s.Require().Empty(s.m.sdsValidationRetries)
	s.Require().Empty(s.m.sdsValidationRetrySince)

	receivedMessage, err := reliability.NewSQLiteRetrievalHintPersistence(s.m.database).
		IsSDSMessageReceived(channelID, messageID)
	s.Require().NoError(err)
	s.Require().True(receivedMessage, "the retried message must be recorded after successful authorization")
}

func (s *MessengerSDSProcessingSuite) TestSDSAuthorizationFailureRetriesWithoutNewTraffic() {
	community, chat := s.sdsCommunity()
	channelID := reliability.BuildChannelID(community.IDString())
	application := s.sdsApplication(&protobuf.ChatMessage{
		ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT, Text: "retry without new traffic",
	}, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, s.m.identity)
	messageID := cryptotypes.EncodeHex(crypto.Keccak256(application))
	sender, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	wrapped, err := sender.WrapOutgoingMessage(application, sds.MessageID(messageID), channelID)
	s.Require().NoError(err)
	s.Require().NoError(sender.Cleanup())

	var authorizationCalls int
	s.Require().NoError(s.m.messaging.SetSDSAuthorizer(messengerSDSAuthorizerFunc(func(sds.AuthorizationMessage) (bool, error) {
		authorizationCalls++
		if authorizationCalls <= 2 {
			return false, fmt.Errorf("community description not loaded yet")
		}
		return true, nil
	})))
	hash := crypto.Keccak256(wrapped)
	received := &messagingtypes.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&s.m.identity.PublicKey), Hash: hash, Payload: wrapped,
	}
	filter := messagingtypes.NewChatFilter(&messagingtypes.ChatFilterConfig{ChatID: chat.ID})
	_, err = s.m.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
		*filter: {received},
	}, false, false)
	s.Require().NoError(err)
	s.Require().Equal(1, authorizationCalls)

	cancel := make(chan struct{})
	quit := make(chan struct{})
	retried := make(chan error, 1)
	go func() {
		defer panics.LogOnPanic()
		runSDSValidationRetryLoopWithBackoff(
			s.m.sdsValidationRetryTrigger, cancel, quit,
			s.m.hasSDSValidationRetries,
			func() {
				_, processErr := s.m.handleRetrievedMessagesWithSDSRetries(nil, false, false, true)
				if processErr != nil {
					retried <- processErr
					return
				}
				if authorizationCalls == 3 {
					retried <- nil
				}
			},
			10*time.Millisecond, 40*time.Millisecond,
		)
	}()
	defer close(cancel)

	select {
	case err := <-retried:
		s.Require().NoError(err)
	case <-time.After(time.Second):
		s.FailNow("queued SDS envelope was not retried without new traffic")
	}
	s.Require().Equal(3, authorizationCalls)
	s.Require().Empty(s.m.sdsValidationRetries)
}

func (s *MessengerSDSProcessingSuite) TestSDSRetryPreservesOriginalProcessingContext() {
	for _, fromArchive := range []bool{true, false} {
		name := "live retried by archive batch"
		if fromArchive {
			name = "archive import retried by live batch"
		}
		s.Run(name, func() {
			community, chat := s.sdsCommunity()
			member, err := crypto.GenerateKey()
			s.Require().NoError(err)
			_, err = community.AddMember(&member.PublicKey, nil, 0)
			s.Require().NoError(err)
			_, err = community.AddMemberToChat(chat.CommunityChatID(), &member.PublicKey, nil, protobuf.CommunityMember_CHANNEL_ROLE_POSTER)
			s.Require().NoError(err)
			s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))

			now := time.Now()
			application := s.sdsApplication(&protobuf.ChatMessage{
				ChatId: chat.ID, MessageType: protobuf.MessageType_COMMUNITY_CHAT,
				Text: name, Clock: uint64(now.UnixMilli()), Timestamp: uint64(now.UnixMilli()),
				ContentType: protobuf.ChatMessage_TEXT_PLAIN,
			}, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, member)
			channelID := reliability.BuildChannelID(community.IDString())
			sender, err := sds.NewReliabilityManager(zap.NewNop(), nil)
			s.Require().NoError(err)
			wrapped, err := sender.WrapOutgoingMessage(application, sds.MessageID(cryptotypes.EncodeHex(crypto.Keccak256(application))), channelID)
			s.Require().NoError(err)
			s.Require().NoError(sender.Cleanup())

			var authorizationCalls int
			s.Require().NoError(s.m.messaging.SetSDSAuthorizer(messengerSDSAuthorizerFunc(func(sds.AuthorizationMessage) (bool, error) {
				authorizationCalls++
				if authorizationCalls <= 2 {
					return false, fmt.Errorf("community description not loaded yet")
				}
				return true, nil
			})))
			hash := crypto.Keccak256(wrapped)
			received := &messagingtypes.ReceivedMessage{
				Sig: crypto.FromECDSAPub(&member.PublicKey), Timestamp: uint32(now.Unix()), Hash: hash, Payload: wrapped, Padding: []byte{},
			}
			filter := messagingtypes.NewChatFilter(&messagingtypes.ChatFilterConfig{ChatID: chat.ID})
			input := map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{*filter: {received}}

			if fromArchive {
				received.ThirdPartyID = "imported message"
				s.Require().NoError(s.m.handleImportedMessages(input))
			} else {
				_, err = s.m.handleRetrievedMessages(input, true, false)
				s.Require().NoError(err)
			}
			s.Require().Len(s.m.sdsValidationRetries, 1)

			// Remove any first-attempt Waku row so the assertion measures retry storage.
			wakuHash := cryptotypes.Bytes2Hex(hash)
			_, err = s.m.database.Exec("DELETE FROM waku_messages WHERE hash = ?", wakuHash)
			s.Require().NoError(err)
			duplicate := *received
			duplicate.ThirdPartyID = ""
			_, err = s.m.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
				*filter: {&duplicate},
			}, fromArchive, !fromArchive)
			s.Require().NoError(err)
			s.Require().Equal(1, authorizationCalls)
			s.Require().Len(s.m.sdsValidationRetries, 1)

			response, err := s.m.handleRetrievedMessagesWithSDSRetries(nil, fromArchive, !fromArchive, true)
			s.Require().NoError(err)
			s.Require().Equal(2, authorizationCalls)
			s.Require().Empty(response.Messages())
			s.Require().Len(s.m.sdsValidationRetries, 1)

			response, err = s.m.handleRetrievedMessagesWithSDSRetries(nil, fromArchive, !fromArchive, true)
			s.Require().NoError(err)
			s.Require().Equal(3, authorizationCalls)
			s.Require().Empty(s.m.sdsValidationRetries)
			s.Require().Len(response.Messages(), 1)
			s.Require().Equal(fromArchive, response.Messages()[0].Seen)
			var stored bool
			s.Require().NoError(s.m.database.QueryRow("SELECT EXISTS(SELECT 1 FROM waku_messages WHERE hash = ?)", wakuHash).Scan(&stored))
			s.Require().Equal(!fromArchive, stored)
		})
	}
}

func (s *MessengerSDSProcessingSuite) TestSDSWrappedLegacyControlsBypassSDSState() {
	community, _ := s.sdsCommunity()
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	application := s.sdsApplication(&protobuf.CommunityRequestToJoin{CommunityId: community.ID()},
		protobuf.ApplicationMetadataMessage_COMMUNITY_REQUEST_TO_JOIN, key)
	peer, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(peer.Cleanup()) })

	for _, channelID := range []string{
		reliability.BuildChannelID(community.IDString()),
		community.IDString() + ":" + community.UniversalChatID(),
	} {
		s.Run(channelID, func() {
			wrapped, err := peer.WrapOutgoingMessage(application, sds.MessageID("legacy-join"), channelID)
			s.Require().NoError(err)
			hash := crypto.Keccak256(wrapped)
			response, err := s.m.messaging.HandleReceivedMessages(&messagingtypes.ReceivedMessage{
				Sig: crypto.FromECDSAPub(&key.PublicKey), Hash: hash, Payload: wrapped,
			})
			s.Require().NoError(err)
			if channelID == community.IDString() {
				s.Require().Len(response.Messages, 1)
				s.Require().True(response.Messages[0].SDSWrapped)
				s.Require().Equal(application, response.Messages[0].EncryptionLayer.Payload)
				s.Require().Empty(response.ConsumedEnvelopeHashes)
			} else {
				s.Require().Empty(response.Messages)
				s.Require().Equal([][]byte{hash}, response.ConsumedEnvelopeHashes)
			}
			store := reliability.NewSQLitePersistence(s.m.database)
			state, err := store.LoadChannel(channelID)
			s.Require().NoError(err)
			s.Require().Empty(state.Meta)
			s.Require().Empty(state.MessageHistory)
			messageID := cryptotypes.EncodeHex(crypto.Keccak256(application))
			received, err := store.IsSDSMessageReceived(channelID, messageID)
			s.Require().NoError(err)
			s.Require().False(received)
			hints, err := store.LoadSDSRetrievalHints(channelID, messageID)
			s.Require().NoError(err)
			s.Require().Empty(hints)
		})
	}
}

func (s *MessengerSDSProcessingSuite) TestSDSWrappedLegacyCommunityDescriptionIsDiscovered() {
	owner := s.newMessenger()
	response, err := owner.CreateCommunity(&requests.CreateCommunity{
		Membership: protobuf.CommunityPermissions_AUTO_ACCEPT,
		Name:       "Legacy SDS community", Color: "#ffffff", Description: "v10.35.5 description",
	}, true)
	s.Require().NoError(err)
	s.Require().Len(response.Communities(), 1)
	community := response.Communities()[0]
	description, err := community.ToProtocolMessageBytes()
	s.Require().NoError(err)
	peer, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(peer.Cleanup()) })
	store := reliability.NewSQLitePersistence(s.m.database)
	messageID := cryptotypes.EncodeHex(crypto.Keccak256(description))

	for _, tc := range []struct {
		channelID  string
		discovered bool
	}{
		{community.IDString() + ":" + community.UniversalChatID(), false},
		// v10.35.5 wraps every public community payload on the community channel.
		{reliability.BuildChannelID(community.IDString()), true},
	} {
		s.Run(tc.channelID, func() {
			wrapped, err := peer.WrapOutgoingMessage(description, sds.MessageID(messageID), tc.channelID)
			s.Require().NoError(err)
			hash := crypto.Keccak256(wrapped)
			_, err = s.m.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
				{}: {{Sig: crypto.FromECDSAPub(&community.PrivateKey().PublicKey), Hash: hash, Payload: wrapped}},
			}, false, false)
			s.Require().NoError(err)

			discovered, err := s.m.communitiesManager.GetByID(community.ID())
			if tc.discovered {
				s.Require().NoError(err)
				s.Require().Equal(community.IDString(), discovered.IDString())
			} else {
				s.Require().ErrorIs(err, communities.ErrOrgNotFound)
			}
			state, err := store.LoadChannel(tc.channelID)
			s.Require().NoError(err)
			s.Require().Empty(state.Meta)
			s.Require().Empty(state.MessageHistory)
			received, err := store.IsSDSMessageReceived(tc.channelID, messageID)
			s.Require().NoError(err)
			s.Require().False(received)
		})
	}
}

func (s *MessengerSDSProcessingSuite) TestSDSCommunityControlMessagesSkipHistory() {
	community, _ := s.sdsCommunity()
	body, err := proto.Marshal(&protobuf.CommunityRequestToJoin{})
	s.Require().NoError(err)
	_, err = s.m.SendMessageToControlNode(context.Background(), community, &common.RawMessage{
		CommunityID: community.ID(),
		MessageType: protobuf.ApplicationMetadataMessage_COMMUNITY_REQUEST_TO_JOIN,
		Payload:     body,
	})
	s.Require().NoError(err)
	state, err := reliability.NewSQLitePersistence(s.m.database).LoadChannel(community.IDString())
	s.Require().NoError(err)
	s.Require().Empty(state.Meta)
	s.Require().Empty(state.MessageHistory)
}

func (s *MessengerSDSProcessingSuite) TestSDSCommunitySyncMembership() {
	community, _ := s.sdsCommunity()
	channelID := reliability.BuildChannelID(community.IDString())
	member, err := crypto.GenerateKey()
	s.Require().NoError(err)
	banned, err := crypto.GenerateKey()
	s.Require().NoError(err)
	outsider, err := crypto.GenerateKey()
	s.Require().NoError(err)
	for _, key := range []*ecdsa.PrivateKey{member, banned} {
		_, err = community.AddMember(&key.PublicKey, nil, 0)
		s.Require().NoError(err)
	}
	_, err = community.BanUserFromCommunity(&banned.PublicKey, &protobuf.CommunityBanInfo{})
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	// Metadata-only SDS wire message; senderId deliberately claims the owner.
	sync := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), "sync")
	sync = protowire.AppendVarint(protowire.AppendTag(sync, 2, protowire.VarintType), 1)
	sync = protowire.AppendString(protowire.AppendTag(sync, 4, protowire.BytesType), channelID)
	sync = protowire.AppendString(protowire.AppendTag(sync, 7, protowire.BytesType), s.m.IdentityPublicKeyString())
	persistence := reliability.NewSQLitePersistence(s.m.database)
	for _, sender := range []struct {
		name    string
		key     *ecdsa.PrivateKey
		allowed bool
	}{
		{"non-member", outsider, false}, {"banned", banned, false},
		{"member-without-posting-role", member, true}, {"owner", s.m.identity, true},
	} {
		s.Run(sender.name, func() {
			before, err := persistence.LoadChannel(channelID)
			s.Require().NoError(err)
			allowed, err := (communitySDSAuthorizer{messenger: s.m}).Authorize(sds.AuthorizationMessage{
				ChannelID: channelID, AuthorizationContext: crypto.FromECDSAPub(&sender.key.PublicKey),
			})
			s.Require().NoError(err)
			s.Require().Equal(sender.allowed, allowed)
			hash := crypto.Keccak256(append(crypto.FromECDSAPub(&sender.key.PublicKey), sync...))
			response, err := s.m.messaging.HandleReceivedMessages(&messagingtypes.ReceivedMessage{
				Sig: crypto.FromECDSAPub(&sender.key.PublicKey), Hash: hash, Payload: sync,
			})
			s.Require().NoError(err)
			s.Require().Empty(response.Messages)
			s.Require().Equal([][]byte{hash}, response.ConsumedEnvelopeHashes)
			after, err := persistence.LoadChannel(channelID)
			s.Require().NoError(err)
			if sender.allowed {
				s.Require().NotEmpty(after.Meta)
			} else {
				s.Require().Equal(before, after)
			}
		})
	}
	allowed, err := (communitySDSAuthorizer{messenger: s.m}).Authorize(sds.AuthorizationMessage{ChannelID: channelID})
	s.Require().NoError(err)
	s.Require().False(allowed, "sync messages require an authenticated transport sender")
}

func (s *MessengerSDSProcessingSuite) TestSDSSyncAuthorizerRequiresCommunityEncryption() {
	community, _ := s.sdsCommunity()
	_, err := community.UpsertTokenPermission(&protobuf.CommunityTokenPermission{
		Id: "members", Type: protobuf.CommunityTokenPermission_BECOME_MEMBER,
	})
	s.Require().NoError(err)
	s.Require().NoError(s.m.communitiesManager.SaveCommunity(community))
	outsider, err := crypto.GenerateKey()
	s.Require().NoError(err)

	authorizer := communitySDSAuthorizer{messenger: s.m}
	for _, tc := range []struct {
		name    string
		signer  *ecdsa.PublicKey
		groupID []byte
		allowed bool
	}{
		{"plaintext", &s.m.identity.PublicKey, nil, false},
		{"different encryption group", &s.m.identity.PublicKey, []byte("different-group"), false},
		{"non-member", &outsider.PublicKey, community.ID(), false},
		{"authorized signer and group", &s.m.identity.PublicKey, community.ID(), true},
	} {
		s.Run(tc.name, func() {
			allowed, err := authorizer.Authorize(sds.AuthorizationMessage{
				ChannelID:            community.IDString(),
				AuthorizationContext: reliability.BuildSDSAuthorizationContext(tc.signer, tc.groupID),
			})
			s.Require().NoError(err)
			s.Require().Equal(tc.allowed, allowed)
		})
	}
}

func (s *MessengerSDSProcessingSuite) TestNonChatReplayAfterRestart() {
	for _, failure := range []string{"none", "handler", "save", "marker", "legacy", "batch"} {
		s.Run(failure, func() {
			chatID := "sds-processing-" + failure
			chat := CreatePublicChat(chatID, s.m.getTimesource())
			s.Require().NoError(s.m.SaveChat(chat))
			key, err := crypto.GenerateKey()
			s.Require().NoError(err)
			body, err := proto.Marshal(&protobuf.EmojiReaction{
				Clock:     s.m.getTimesource().GetCurrentTime(),
				MessageId: "referenced-message", ChatId: chatID,
				Type:        protobuf.EmojiReaction_SAD,
				MessageType: protobuf.MessageType_PUBLIC_GROUP,
			})
			s.Require().NoError(err)
			application, err := v1protocol.WrapIntoAppLayerMessage(body, protobuf.ApplicationMetadataMessage_EMOJI_REACTION, key)
			s.Require().NoError(err)
			id := messagingtypes.MessageID(&key.PublicKey, application).String()
			sender, err := sds.NewReliabilityManager(zap.NewNop(), nil)
			s.Require().NoError(err)
			wrapped, err := sender.WrapOutgoingMessage(application, sds.MessageID(cryptotypes.EncodeHex(crypto.Keccak256(application))), chatID)
			s.Require().NoError(err)
			s.Require().NoError(sender.Cleanup())
			if failure == "legacy" {
				wrapped = application
			}

			core, logs := observer.New(zap.DebugLevel)
			oldLogger := s.m.logger
			s.m.logger = zap.New(core)
			defer func() { s.m.logger = oldLogger }()
			receiver := s.m
			restart := func() {
				receiver, err = newRunningTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{
					privateKey:  s.m.identity,
					appDatabase: s.m.database,
					logger:      zap.New(core),
				})
				s.Require().NoError(err)
			}
			firstEnvelopeHash := crypto.Keccak256([]byte(chatID + "-1"))
			attempt := 0
			deliver := func() (*MessengerResponse, error) {
				attempt++
				hashSequence := attempt
				if (failure == "handler" || failure == "save") && attempt == 2 {
					hashSequence = 1
				}
				envelopes := []*messagingtypes.ReceivedMessage{{
					Sig:     crypto.FromECDSAPub(&key.PublicKey),
					Hash:    crypto.Keccak256([]byte(fmt.Sprintf("%s-%d", chatID, hashSequence))),
					Payload: wrapped,
				}}
				if failure == "batch" {
					envelopes = append(envelopes, &messagingtypes.ReceivedMessage{
						Sig:     crypto.FromECDSAPub(&key.PublicKey),
						Hash:    crypto.Keccak256([]byte(fmt.Sprintf("%s-%d-duplicate", chatID, attempt))),
						Payload: wrapped,
					})
				}
				return receiver.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
					{}: envelopes,
				}, false, false)
			}
			if failure == "handler" || failure == "save" || failure == "marker" {
				table, operation := "emoji_reactions", "INSERT"
				if failure == "save" {
					table, operation = "chats", "INSERT"
				} else if failure == "marker" {
					table = "processed_sds_messages"
				}
				_, err := s.m.database.Exec(fmt.Sprintf(
					"CREATE TRIGGER fail_sds_processing BEFORE %s ON %s BEGIN SELECT RAISE(ABORT, 'injected processing failure'); END",
					operation, table))
				s.Require().NoError(err)
				response, deliveryErr := deliver()
				switch failure {
				case "handler":
					s.Require().NoError(deliveryErr)
				case "save":
					s.Require().Error(deliveryErr)
				case "marker":
					s.Require().NoError(deliveryErr)
					s.Require().Len(response.EmojiReactions(), 1)
					s.Require().Equal(1, logs.FilterMessage("failed to persist processed SDS messages").Len())
				}
				processed, err := s.m.persistence.IsSDSMessageProcessed(id)
				s.Require().NoError(err)
				s.Require().False(processed)
				var confirmed bool
				err = s.m.database.QueryRow("SELECT EXISTS(SELECT 1 FROM transport_message_cache WHERE id = ?)", cryptotypes.EncodeHex(firstEnvelopeHash)).Scan(&confirmed)
				s.Require().NoError(err)
				s.Require().Equal(failure == "marker", confirmed)
				_, err = s.m.database.Exec("DROP TRIGGER fail_sds_processing")
				s.Require().NoError(err)
				if failure == "marker" {
					return
				}
				restart()
			}

			response, err := deliver()
			s.Require().NoError(err)
			if failure != "save" {
				s.Require().Len(response.EmojiReactions(), 1)
			}
			processed, err := s.m.persistence.IsSDSMessageProcessed(id)
			s.Require().NoError(err)
			s.Require().Equal(failure != "legacy", processed)
			exists, err := s.m.messageExists(id, map[string]bool{})
			s.Require().NoError(err)
			s.Require().False(exists, "the user_messages duplicate lookup must not mask this test")
			handlerCalls := logs.FilterMessage("handling EmojiReaction").Len()
			if failure == "batch" {
				s.Require().Equal(1, handlerCalls)
			}

			restart()
			response, err = deliver()
			s.Require().NoError(err)
			s.Require().Empty(response.EmojiReactions())
			if failure == "legacy" {
				handlerCalls++
			}
			s.Require().Equal(handlerCalls, logs.FilterMessage("handling EmojiReaction").Len())
		})
	}
}

func (s *MessengerSDSProcessingSuite) TestCommunityDescriptionRetainsReplayException() {
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	application, err := v1protocol.WrapIntoAppLayerMessage([]byte{0xff}, protobuf.ApplicationMetadataMessage_COMMUNITY_DESCRIPTION, key)
	s.Require().NoError(err)
	messages := common.NewStatusMessages([]*messagingtypes.Message{{
		SDSWrapped:      true,
		TransportLayer:  messagingtypes.TransportLayer{Message: &messagingtypes.ReceivedMessage{}},
		EncryptionLayer: messagingtypes.EncryptionLayer{Payload: application},
	}})
	id := cryptotypes.EncodeHex(messages[0].ApplicationLayer.ID)
	s.Require().NoError(s.m.persistence.MarkSDSMessagesProcessed(map[string]bool{id: true}, s.m.getTimesource().GetCurrentTime()))
	// Malformed protobuf must reach dispatch rather than being suppressed by
	// the marker: descriptions can be retried after keys become available.
	err = s.m.processStatusMessage(nil, s.m.buildMessageState(), messages[0], messagingtypes.ChatFilter{}, false, zap.NewNop())
	s.Require().Error(err)
}

func (s *MessengerSDSProcessingSuite) TestChatMessagesUseUserMessagesForDeduplication() {
	chat := CreatePublicChat("sds-chat-dedup", s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	sender, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	defer func() { s.Require().NoError(sender.Cleanup()) }()

	for _, hasLegacyMarker := range []bool{false, true} {
		message := buildTestMessage(*chat)
		message.Text = fmt.Sprintf("chat message with legacy marker: %t", hasLegacyMarker)
		body, err := proto.Marshal(message.ChatMessage)
		s.Require().NoError(err)
		application, err := v1protocol.WrapIntoAppLayerMessage(body, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, key)
		s.Require().NoError(err)
		id := messagingtypes.MessageID(&key.PublicKey, application).String()
		if hasLegacyMarker {
			s.Require().NoError(s.m.persistence.MarkSDSMessagesProcessed(map[string]bool{id: true}, s.m.getTimesource().GetCurrentTime()))
		}
		wrapped, err := sender.WrapOutgoingMessage(application, sds.MessageID(cryptotypes.EncodeHex(crypto.Keccak256(application))), chat.ID)
		s.Require().NoError(err)
		envelope := &messagingtypes.ReceivedMessage{
			Sig:       crypto.FromECDSAPub(&key.PublicKey),
			Hash:      crypto.Keccak256(wrapped),
			Timestamp: uint32(s.m.getTimesource().GetCurrentTime() / 1000),
			Payload:   wrapped,
		}
		deliver := func() *MessengerResponse {
			response, err := s.m.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
				{}: {envelope},
			}, false, false)
			s.Require().NoError(err)
			return response
		}
		s.Require().Len(deliver().Messages(), 1)
		processed, err := s.m.persistence.IsSDSMessageProcessed(id)
		s.Require().NoError(err)
		s.Require().Equal(hasLegacyMarker, processed)
		envelope.Hash = crypto.Keccak256(envelope.Hash)
		s.Require().Empty(deliver().Messages())
	}
}

func TestProcessedSDSMessagePersistence(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	persistence := newSQLitePersistence(db)
	processed, err := persistence.IsSDSMessageProcessed("message")
	require.NoError(t, err)
	require.False(t, processed)
	require.NoError(t, persistence.MarkSDSMessagesProcessed(map[string]bool{"message": true}, 100))
	require.NoError(t, persistence.MarkSDSMessagesProcessed(map[string]bool{"message": true, "recent": true}, 200))
	processed, err = newSQLitePersistence(db).IsSDSMessageProcessed("message")
	require.NoError(t, err)
	require.True(t, processed)
	require.NoError(t, persistence.CleanProcessedSDSMessages(200))
	processed, err = persistence.IsSDSMessageProcessed("message")
	require.NoError(t, err)
	require.False(t, processed)
	processed, err = persistence.IsSDSMessageProcessed("recent")
	require.NoError(t, err)
	require.True(t, processed)

	_, err = db.Exec(`CREATE TRIGGER fail_sds_marker BEFORE INSERT ON processed_sds_messages
		BEGIN SELECT RAISE(ABORT, 'injected marker failure'); END`)
	require.NoError(t, err)
	require.Error(t, persistence.MarkSDSMessagesProcessed(map[string]bool{"retryable": true}, 200))
	processed, err = persistence.IsSDSMessageProcessed("retryable")
	require.NoError(t, err)
	require.False(t, processed)
}

func (s *MessengerSDSProcessingSuite) TestMalformedSDSMessagesAreRejectedWithoutRetry() {
	community, _ := s.sdsCommunity()
	channelID := reliability.BuildChannelID(community.IDString())
	sender, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(sender.Cleanup()) })
	malformedChat, err := v1protocol.WrapIntoAppLayerMessage(
		[]byte{0xff}, protobuf.ApplicationMetadataMessage_CHAT_MESSAGE, s.m.identity,
	)
	s.Require().NoError(err)
	persistence := reliability.NewSQLitePersistence(s.m.database)
	before, err := persistence.LoadChannel(channelID)
	s.Require().NoError(err)
	cache := transport.NewSQLiteProcessedMessageIDsCachePersistence(s.m.database)
	hints := reliability.NewSQLiteRetrievalHintPersistence(s.m.database)

	for _, tc := range []struct {
		name    string
		content []byte
	}{
		{"malformed application", []byte{0xff}},
		{"malformed chat payload", malformedChat},
	} {
		s.Run(tc.name, func() {
			id := cryptotypes.EncodeHex(crypto.Keccak256(tc.content))
			wrapped, err := sender.WrapOutgoingMessage(tc.content, sds.MessageID(id), channelID)
			s.Require().NoError(err)
			hash := crypto.Keccak256(wrapped)
			envelope := &messagingtypes.ReceivedMessage{
				Sig: crypto.FromECDSAPub(&s.m.identity.PublicKey), Hash: hash, Payload: wrapped,
			}

			response, err := s.m.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
				{}: {envelope},
			}, false, false)
			s.Require().NoError(err)
			s.Require().Empty(response.Messages())
			s.Require().Empty(s.m.sdsValidationRetries)
			s.Require().Empty(s.m.sdsValidationRetrySince)

			hashID := cryptotypes.EncodeHex(hash)
			processed, err := cache.Hits([]string{hashID})
			s.Require().NoError(err)
			s.Require().True(processed[hashID])
			dependencyHits, err := cache.DependencyHits([]string{hashID})
			s.Require().NoError(err)
			s.Require().Empty(dependencyHits)
			received, err := hints.IsSDSMessageReceived(channelID, id)
			s.Require().NoError(err)
			s.Require().False(received)
			after, err := persistence.LoadChannel(channelID)
			s.Require().NoError(err)
			s.Require().Equal(before, after)
		})
	}
}

func (s *MessengerSDSProcessingSuite) TestSDSUnknownCommunitySyncRequiresLocalFilterToRetry() {
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	channelID := cryptotypes.EncodeHex(crypto.CompressPubkey(&key.PublicKey))
	authorizer := communitySDSAuthorizer{messenger: s.m}
	message := sds.AuthorizationMessage{
		ChannelID: channelID, AuthorizationContext: crypto.FromECDSAPub(&key.PublicKey),
	}

	allowed, err := authorizer.Authorize(message)
	s.Require().NoError(err)
	s.Require().False(allowed)

	_, err = s.m.messaging.InitPublicChats(messagingtypes.ChatsToInitialize{
		{ChatID: communitySDSSyncTopic(channelID)},
	})
	s.Require().NoError(err)
	allowed, err = authorizer.Authorize(message)
	s.Require().ErrorIs(err, communities.ErrOrgNotFound)
	s.Require().False(allowed)

	// A missing signer is permanent even while the community is loading.
	message.AuthorizationContext = nil
	allowed, err = authorizer.Authorize(message)
	s.Require().NoError(err)
	s.Require().False(allowed)
}
