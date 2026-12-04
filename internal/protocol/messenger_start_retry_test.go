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
