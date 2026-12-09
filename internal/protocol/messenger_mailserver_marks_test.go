package protocol

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/pkg/messaging"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
	"github.com/status-im/status-go/pkg/services/mailservers"
)

func TestMessengerSyncMarksSuite(t *testing.T) {
	suite.Run(t, new(MessengerSyncMarksSuite))
}

// MessengerSyncMarksSuite checks that sync marks move only after the history a
// store query fetched is processed. The sender and the receiver use separate
// environments, so the message reaches the receiver only as a store result.
type MessengerSyncMarksSuite struct {
	suite.Suite

	senderEnv   *messaging.TestMessagingEnvironment
	receiverEnv *messaging.TestMessagingEnvironment
	sender      *Messenger
	receiver    *Messenger
	chat        *Chat
	filters     messagingtypes.ChatFilters
	stored      messaging.SentEnvelope
}

func (s *MessengerSyncMarksSuite) SetupTest() {
	var err error
	s.senderEnv, err = messaging.NewTestMessagingEnvironment()
	s.Require().NoError(err)
	s.Require().NoError(s.senderEnv.Setup(s.T()))
	s.receiverEnv, err = messaging.NewTestMessagingEnvironment()
	s.Require().NoError(err)
	s.Require().NoError(s.receiverEnv.Setup(s.T()))

	s.sender, err = newTestMessenger(s.T(), s.senderEnv, testMessengerConfig{})
	s.Require().NoError(err)
	s.receiver, err = newTestMessenger(s.T(), s.receiverEnv, testMessengerConfig{})
	s.Require().NoError(err)
	for _, m := range []*Messenger{s.sender, s.receiver} {
		s.Require().NoError(m.messaging.Start())
		messenger := m
		s.T().Cleanup(func() { s.Require().NoError(messenger.messaging.Stop()) })
	}
	s.receiver.mailserversDatabase = mailservers.NewDB(s.receiver.database)
	s.Require().NoError(s.receiver.settings.SaveSettingField(settings.DefaultSyncPeriod, uint(30*24*60*60)))

	s.chat = CreatePublicChat("sync-marks", s.receiver.getTimesource())
	s.Require().NoError(s.receiver.SaveChat(s.chat))
	s.filters, err = s.receiver.Join(s.chat)
	s.Require().NoError(err)
	s.Require().NotEmpty(s.filters)

	senderChat := CreatePublicChat("sync-marks", s.sender.getTimesource())
	s.Require().NoError(s.sender.SaveChat(senderChat))
	_, err = s.sender.Join(senderChat)
	s.Require().NoError(err)
	_, err = s.sender.SendChatMessage(context.Background(), buildTestMessage(*senderChat))
	s.Require().NoError(err)

	contentTopic := wakutypes.BytesToTopic(s.filters[0].ContentTopic().Bytes()).ContentTopic()
	s.Require().Eventually(func() bool {
		for _, env := range s.senderEnv.SentEnvelopes() {
			if env.ContentTopic == contentTopic {
				s.stored = env
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond, "sender did not send the message")
}

// replyFromStore makes every store query return the sender's message, and runs
// beforeReturn just before the query returns.
func (s *MessengerSyncMarksSuite) replyFromStore(beforeReturn func()) {
	s.receiverEnv.SetProcessMailserverBatchHook(func(context.Context, wakutypes.MailserverBatch, uint64, func(int) (bool, uint64), bool) error {
		if err := s.receiverEnv.InjectStoredEnvelope(s.stored); err != nil {
			return err
		}
		if beforeReturn != nil {
			beforeReturn()
		}
		return nil
	})
	s.T().Cleanup(func() { s.receiverEnv.SetProcessMailserverBatchHook(nil) })
}

func (s *MessengerSyncMarksSuite) lastRequest() int {
	topics, err := s.receiver.mailserversDatabase.Topics()
	s.Require().NoError(err)
	for _, topic := range topics {
		if topic.ContentTopic == s.filters[0].ContentTopic().String() {
			return topic.LastRequest
		}
	}
	return 0
}

func (s *MessengerSyncMarksSuite) TestMarksMoveAfterFetchedHistoryIsSaved() {
	s.replyFromStore(nil)

	_, err := s.receiver.syncFilters(s.filters)
	s.Require().NoError(err)

	// No retrieve loop runs here: the message is saved only if the sync
	// processed it before writing the marks.
	messages, _, err := s.receiver.MessageByChatID(s.chat.ID, "", "", 10)
	s.Require().NoError(err)
	s.Require().Len(messages, 1)
	s.Require().NotZero(s.lastRequest())
}

func (s *MessengerSyncMarksSuite) TestMarksStayWhenADrainFailed() {
	// A drain elsewhere failed while the query ran: it may have held part of
	// the fetched history.
	s.replyFromStore(func() { s.receiver.retrieveFailures.Add(1) })

	_, err := s.receiver.syncFilters(s.filters)
	s.Require().ErrorIs(err, errFetchedHistoryNotProcessed)
	s.Require().Zero(s.lastRequest())
}
