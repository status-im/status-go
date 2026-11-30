package protocol

import (
	"github.com/golang/protobuf/proto"
	"github.com/waku-org/sds-go-bindings/sds"

	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	v1protocol "github.com/status-im/status-go/internal/protocol/v1"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

// A member's encryption keys request has no clock or nonce, so a repeat is
// byte-identical. The control node must still serve it.
func (s *MessengerCommunitiesSuite) TestRepeatedEncryptionKeysRequestIsServed() {
	community, _ := s.createCommunity()
	s.advertiseCommunityTo(community, s.owner, s.alice)
	s.joinCommunity(community, s.owner, s.alice)

	buildRequest := func() []byte {
		payload, err := proto.Marshal(&protobuf.CommunityEncryptionKeysRequest{CommunityId: community.ID()})
		s.Require().NoError(err)
		application, err := v1protocol.WrapIntoAppLayerMessage(
			payload, protobuf.ApplicationMetadataMessage_COMMUNITY_ENCRYPTION_KEYS_REQUEST, s.alice.identity)
		s.Require().NoError(err)
		return application
	}
	first, second := buildRequest(), buildRequest()
	s.Require().Equal(first, second, "two sends of the same request are byte-identical")
	messageID := messagingtypes.MessageID(&s.alice.identity.PublicKey, first).String()

	sender, err := sds.NewReliabilityManager(s.alice.logger, nil)
	s.Require().NoError(err)
	defer func() { s.Require().NoError(sender.Cleanup()) }()

	rateLimitKey := communityEncryptionKeyRequestRateLimitKey{
		communityID: community.IDString(),
		memberID:    crypto.PubkeyToHex(&s.alice.identity.PublicKey),
	}
	served := func() bool {
		s.owner.communityEncryptionKeyRequestRateLimitMu.Lock()
		defer s.owner.communityEncryptionKeyRequestRateLimitMu.Unlock()
		_, ok := s.owner.communityEncryptionKeyRequestLastServed[rateLimitKey]
		return ok
	}
	// Forget the previous request so the rate limit cannot hide the outcome.
	resetRateLimit := func() {
		s.owner.communityEncryptionKeyRequestRateLimitMu.Lock()
		defer s.owner.communityEncryptionKeyRequestRateLimitMu.Unlock()
		delete(s.owner.communityEncryptionKeyRequestLastServed, rateLimitKey)
	}
	deliver := func(application []byte, envelope string) {
		wrapped, err := sender.WrapOutgoingMessage(
			application, sds.MessageID(cryptotypes.EncodeHex(crypto.Keccak256([]byte(envelope)))), community.IDString())
		s.Require().NoError(err)
		_, err = s.owner.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
			{}: {{
				Sig:     crypto.FromECDSAPub(&s.alice.identity.PublicKey),
				Dst:     crypto.FromECDSAPub(community.PublicKey()),
				Hash:    crypto.Keccak256([]byte(envelope)),
				Payload: wrapped,
			}},
		}, false, false)
		s.Require().NoError(err)
	}

	resetRateLimit()
	deliver(first, "first keys request")
	s.Require().True(served(), "the first request must reach the handler")
	processed, err := s.owner.persistence.IsSDSMessageProcessed(messageID)
	s.Require().NoError(err)
	s.Require().False(processed, "repeatable requests should not get a durable marker")
	// A marker written by an older receiver must not suppress the next request.
	s.Require().NoError(s.owner.persistence.MarkSDSMessagesProcessed(map[string]bool{messageID: true}, s.owner.getTimesource().GetCurrentTime()))

	resetRateLimit()
	deliver(second, "second keys request")
	s.Require().True(served(), "a later identical keys request must reach the handler again")
}

// Leaving a community should not keep its SDS channel state forever.
func (s *MessengerCommunitiesSuite) TestLeaveCommunityDropsSDSChannelState() {
	community, chat := s.createCommunity()
	s.advertiseCommunityTo(community, s.owner, s.alice)
	s.joinCommunity(community, s.owner, s.alice)

	message := buildTestMessage(*chat)
	_, err := s.alice.SendChatMessage(s.T().Context(), message)
	s.Require().NoError(err)

	count := func() int {
		var rows int
		s.Require().NoError(s.alice.database.QueryRow(
			`SELECT (SELECT COUNT(*) FROM sds_channel_metadata WHERE channel_id = ?) +
			        (SELECT COUNT(*) FROM sds_channel_history WHERE channel_id = ?)`,
			community.IDString(), community.IDString(),
		).Scan(&rows))
		return rows
	}
	s.Require().NotZero(count(), "sending in the community must persist SDS channel state")

	_, err = s.alice.LeaveCommunity(community.ID())
	s.Require().NoError(err)
	s.Require().Zero(count(), "leaving the community must drop its SDS channel state")
}
