package protocol

import (
	"fmt"
	"testing"

	"github.com/golang/protobuf/proto"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/waku-org/sds-go-bindings/sds"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	v1protocol "github.com/status-im/status-go/internal/protocol/v1"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

func TestMessengerSDSProcessingSuite(t *testing.T) {
	suite.Run(t, new(MessengerSDSProcessingSuite))
}

func TestSDSJoinRequestDeduplicationRequiresNonce(t *testing.T) {
	for _, nonce := range [][]byte{nil, []byte("per-send nonce")} {
		payload, err := proto.Marshal(&protobuf.CommunityRequestToJoin{RequestNonce: nonce})
		require.NoError(t, err)
		require.Equal(t, len(nonce) > 0, shouldDeduplicateSDSMessage(common.ApplicationLayer{
			Type:    protobuf.ApplicationMetadataMessage_COMMUNITY_REQUEST_TO_JOIN,
			Payload: payload,
		}))
	}
}

type MessengerSDSProcessingSuite struct {
	MessengerBaseTestSuite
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

func (s *MessengerSDSProcessingSuite) TestInvalidApplicationMessageIsConfirmed() {
	sender, err := sds.NewReliabilityManager(zap.NewNop(), nil)
	s.Require().NoError(err)
	wrapped, err := sender.WrapOutgoingMessage([]byte{0xff}, "malformed-application", "sds-malformed")
	s.Require().NoError(err)
	s.Require().NoError(sender.Cleanup())
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	core, logs := observer.New(zap.DebugLevel)
	oldLogger := s.m.logger
	s.m.logger = zap.New(core)
	defer func() { s.m.logger = oldLogger }()
	envelope := &messagingtypes.ReceivedMessage{
		Sig:     crypto.FromECDSAPub(&key.PublicKey),
		Hash:    crypto.Keccak256(wrapped),
		Payload: wrapped,
	}
	response, err := s.m.handleRetrievedMessages(map[messagingtypes.ChatFilter][]*messagingtypes.ReceivedMessage{
		{}: {envelope},
	}, false, false)
	s.Require().NoError(err)
	s.Require().Empty(response.Messages())
	s.Require().Equal(1, logs.FilterMessage("discarding malformed SDS application message").Len())
	var confirmed bool
	err = s.m.database.QueryRow("SELECT EXISTS(SELECT 1 FROM transport_message_cache WHERE id = ?)", cryptotypes.EncodeHex(envelope.Hash)).Scan(&confirmed)
	s.Require().NoError(err)
	s.Require().True(confirmed)
}
