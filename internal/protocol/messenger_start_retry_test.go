package protocol

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/status-im/status-go/pkg/messaging"
)

func TestMessengerStartRetrySuite(t *testing.T) {
	suite.Run(t, new(MessengerStartRetrySuite))
}

type MessengerStartRetrySuite struct {
	suite.Suite
	messagingEnv *messaging.TestMessagingEnvironment
}

func (s *MessengerStartRetrySuite) SetupTest() {
	var err error
	s.messagingEnv, err = messaging.NewTestMessagingEnvironment()
	s.Require().NoError(err)
	s.Require().NoError(s.messagingEnv.Setup(s.T()))
}

func (s *MessengerStartRetrySuite) TestFailedStartCanBeRetried() {
	m, err := newTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{})
	s.Require().NoError(err)
	s.Require().NoError(m.messaging.Start())
	s.T().Cleanup(func() { s.NoError(m.messaging.Stop()) })

	_, err = m.database.Exec(`ALTER TABLE bookmarks RENAME TO bookmarks_hidden`)
	s.Require().NoError(err)

	_, err = m.Start()
	s.Require().Error(err)
	s.False(m.started)
	filtersAfterFailure := len(m.messaging.ChatFilters())
	s.Require().NotZero(filtersAfterFailure)

	_, err = m.database.Exec(`ALTER TABLE bookmarks_hidden RENAME TO bookmarks`)
	s.Require().NoError(err)

	_, err = m.Start()
	s.Require().NoError(err)
	s.True(m.started)
	s.Equal(filtersAfterFailure, len(m.messaging.ChatFilters()), "the retry adds no duplicate filters")
	s.NoError(m.Shutdown())
}

func (s *MessengerStartRetrySuite) TestAFailedMessagingStartStopsTheEncryptionPublisherItStarted() {
	m, err := newTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{})
	s.Require().NoError(err)
	// The reliability layer reads its epoch once the encryption publisher runs.
	_, err = m.database.Exec(`ALTER TABLE mvds_epoch RENAME TO mvds_epoch_hidden`)
	s.Require().NoError(err)

	s.Require().Error(m.messaging.Start())
	failed := m.messaging.EncryptionSubscriptions()
	s.Require().NotNil(failed)
	select {
	case <-failed.Quit:
	default:
		s.Fail("the failed start leaves its encryption publisher running")
	}

	_, err = m.database.Exec(`ALTER TABLE mvds_epoch_hidden RENAME TO mvds_epoch`)
	s.Require().NoError(err)
	s.Require().NoError(m.messaging.Start())
	retried := m.messaging.EncryptionSubscriptions()
	select {
	case <-retried.Quit:
		s.Fail("the retried start's publisher runs")
	default:
	}
	s.Require().NoError(m.messaging.Stop())
}

func (s *MessengerStartRetrySuite) TestAStoppedMessagingLayerCanBeStoppedAgain() {
	m, err := newTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{})
	s.Require().NoError(err)
	s.Require().NoError(m.messaging.Start())
	s.Require().NoError(m.messaging.Stop())

	s.Require().NotPanics(func() { s.Require().NoError(m.messaging.Stop()) })
}
