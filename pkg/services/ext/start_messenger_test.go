package ext

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/connection"
	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/pausable"
	"github.com/status-im/status-go/internal/protocol"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/internal/timesource"
	"github.com/status-im/status-go/pkg/messaging"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/messaging/waku/fleets"
	"github.com/status-im/status-go/pkg/services/media"
)

type StartMessengerSuite struct {
	suite.Suite

	svc *Service
}

func TestStartMessengerSuite(t *testing.T) {
	suite.Run(t, new(StartMessengerSuite))
}

func (s *StartMessengerSuite) SetupTest() {
	s.svc = &Service{logger: zap.NewNop()}
	// The logos-delivery backend can't be built without a fleet, so the init paths run on go-waku.
	s.svc.config.WakuV2Config.Backend = messaging.BackendNameGoWaku
}

type fakeMessaging struct {
	starts   int
	startErr error
	onStop   func()
	stopErr  error
}

func (m *fakeMessaging) Start() error {
	m.starts++
	return m.startErr
}

func (m *fakeMessaging) Stop() error {
	if m.onStop != nil {
		m.onStop()
	}
	return m.stopErr
}

func (m *fakeMessaging) Metrics() string { return "" }

func (m *fakeMessaging) ConnectionStatus() messagingtypes.ConnectionStatus {
	return messagingtypes.ConnectionStatus{}
}

func (m *fakeMessaging) TrafficReport() messagingtypes.TrafficReport {
	return messagingtypes.TrafficReport{}
}

func (m *fakeMessaging) ResetTrafficStats() {}

func (m *fakeMessaging) PeerID() peer.ID { return "" }

type fakeMessenger struct {
	starts    int
	failStart bool
}

func (m *fakeMessenger) Start() (*protocol.MessengerResponse, error) {
	m.starts++
	if m.failStart {
		return nil, errors.New("messenger start failed")
	}
	return &protocol.MessengerResponse{}, nil
}

func (m *fakeMessenger) ConnectionChanged(connection.State) {}

func (m *fakeMessenger) StartRetrieveMessagesLoop(time.Duration, <-chan struct{}) {}

func (s *StartMessengerSuite) TestARetriedStartDoesNotRestartMessaging() {
	messaging := &fakeMessaging{}
	s.svc.messaging = messaging
	messenger := &fakeMessenger{failStart: true}
	s.svc.messengerSeam = messenger

	_, err := s.svc.StartMessenger()
	s.Require().Error(err)

	messenger.failStart = false
	_, err = s.svc.StartMessenger()
	s.Require().NoError(err)
	s.Require().Equal(1, messaging.starts)
	s.Require().Equal(2, messenger.starts)

	response, err := s.svc.StartMessenger()
	s.Require().NoError(err)
	s.Require().True(response.IsEmpty(), "a start of a started messenger is a no-op")
	s.Require().Equal(2, messenger.starts)

	s.Require().NoError(s.svc.Stop())
	s.svc.messaging = messaging
	_, err = s.svc.StartMessenger()
	s.Require().NoError(err)
	s.Require().Equal(2, messaging.starts)
}

func (s *StartMessengerSuite) TestAStartAfterStopFailsWithoutPanicking() {
	s.Require().NoError(s.svc.Stop())
	s.Require().NotPanics(func() {
		_, err := s.svc.StartMessenger()
		s.Require().Error(err)
	})
}

func (s *StartMessengerSuite) TestAStartDuringStopWaitsAndFindsNoMessaging() {
	inStop := make(chan struct{})
	release := make(chan struct{})
	messaging := &fakeMessaging{onStop: func() {
		close(inStop)
		<-release
	}}
	s.svc.messaging = messaging
	s.svc.messengerSeam = &fakeMessenger{}

	stopDone := make(chan error)
	go func() { stopDone <- s.svc.Stop() }()
	<-inStop

	locked := s.svc.startMu.TryLock()
	if locked {
		s.svc.startMu.Unlock()
	}
	s.Require().False(locked, "the teardown holds the lock a start takes, so a start waits for it")
	close(release)
	s.Require().NoError(<-stopDone)

	_, err := s.svc.StartMessenger()
	s.Require().Error(err, "the session is stopped: there is no messaging layer to start")
	s.Require().Zero(messaging.starts)
}

func (s *StartMessengerSuite) TestAFailedMessagingStartStaysRetryable() {
	messaging := &fakeMessaging{startErr: errors.New("messaging start failed")}
	s.svc.messaging = messaging
	messenger := &fakeMessenger{}
	s.svc.messengerSeam = messenger

	_, err := s.svc.StartMessenger()
	s.Require().Error(err)
	s.Require().Zero(messenger.starts)

	messaging.startErr = nil
	_, err = s.svc.StartMessenger()
	s.Require().NoError(err)
	s.Require().Equal(2, messaging.starts)
	s.Require().Equal(1, messenger.starts)
}

func (s *StartMessengerSuite) TestAFailedStopDropsTheMessagingLayer() {
	messaging := &fakeMessaging{}
	s.svc.messaging = messaging
	s.svc.messengerSeam = &fakeMessenger{}
	_, err := s.svc.StartMessenger()
	s.Require().NoError(err)

	stops := 0
	messaging.onStop = func() {
		stops++
		if stops > 1 {
			panic("close of closed channel")
		}
	}
	messaging.stopErr = errors.New("stop failed")
	s.Require().Error(s.svc.Stop())
	s.Require().Nil(s.svc.currentMessaging(), "a messaging layer that failed to stop can't be started again")

	notADir := filepath.Join(s.T().TempDir(), "file")
	s.Require().NoError(os.WriteFile(notADir, nil, 0600))
	s.svc.config.ShhextConfig.PFSEnabled = true
	s.svc.config.RootDataDir = filepath.Join(notADir, "data")
	s.Require().NotPanics(func() { s.Require().Error(s.svc.InitProtocol(InitProtocolParams{})) })
	s.Require().NotPanics(func() { s.Require().NoError(s.svc.Stop()) })
	s.Require().Equal(1, stops)

	_, err = s.svc.StartMessenger()
	s.Require().Error(err, "there is no messaging layer to start")
	fresh := &fakeMessaging{}
	s.svc.messaging = fresh
	_, err = s.svc.StartMessenger()
	s.Require().NoError(err)
	s.Require().Equal(1, fresh.starts)
	s.Require().Equal(1, messaging.starts)
}

func (s *StartMessengerSuite) TestAStoppedMessagingLayerCanBeStoppedAgain() {
	// The build's default backend; logos-delivery picks its preset by the fleet. The
	// layers aren't started, so no node dials the fleet.
	s.svc.config.WakuV2Config.Backend = ""
	s.svc.config.ClusterConfig.Fleet = fleets.StatusStaging
	s.svc.config.ShhextConfig.PFSEnabled = true
	s.svc.config.RootDataDir = s.T().TempDir()
	appDB, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.NoError(appDB.Close()) })
	identity, err := crypto.GenerateKey()
	s.Require().NoError(err)
	params := InitProtocolParams{
		Identity:   identity,
		Account:    &multiaccounts.Account{KeyUID: "0x1"},
		AppDB:      appDB,
		TimeSource: timesource.DefaultService(),
	}

	s.Require().NoError(s.svc.InitProtocol(params))
	stopped := s.svc.currentMessaging()
	s.Require().NotNil(stopped)
	s.Require().NoError(s.svc.Stop())
	s.Require().NotPanics(func() { s.Require().NoError(stopped.Stop()) })

	s.Require().NoError(s.svc.InitProtocol(params))
	fresh := s.svc.currentMessaging()
	s.Require().NotNil(fresh)
	s.Require().NotSame(stopped, fresh)
	s.Require().NoError(s.svc.Stop())
}

func (s *StartMessengerSuite) TestAFailedInitProtocolLeavesNothingToStart() {
	notADir := filepath.Join(s.T().TempDir(), "file")
	s.Require().NoError(os.WriteFile(notADir, nil, 0600))
	s.svc.config.ShhextConfig.PFSEnabled = true
	s.svc.config.RootDataDir = filepath.Join(notADir, "data")

	messaging := &fakeMessaging{}
	s.svc.messaging = messaging
	s.svc.messengerSeam = &fakeMessenger{}

	s.Require().Error(s.svc.InitProtocol(InitProtocolParams{}))

	_, err := s.svc.StartMessenger()
	s.Require().Error(err, "the stopped messaging layer is not started again")
	s.Require().Zero(messaging.starts)
}

func (s *StartMessengerSuite) TestAFailedMessengerInitPublishesNothing() {
	s.svc.config.ShhextConfig.PFSEnabled = true
	s.svc.config.RootDataDir = s.T().TempDir()
	appDB, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.NoError(appDB.Close()) })
	// The messenger options can't read the settings, so the init fails after the
	// messaging layer is built.
	_, err = appDB.Exec(`ALTER TABLE settings RENAME TO settings_hidden`)
	s.Require().NoError(err)
	identity, err := crypto.GenerateKey()
	s.Require().NoError(err)

	err = s.svc.InitProtocol(InitProtocolParams{
		Identity:   identity,
		Account:    &multiaccounts.Account{KeyUID: "0x1"},
		AppDB:      appDB,
		TimeSource: timesource.DefaultService(),
	})
	s.Require().ErrorContains(err, "settings")

	s.Require().Nil(s.svc.currentMessaging())
	s.Require().Nil(s.svc.currentMessenger())
	_, err = s.svc.StartMessenger()
	s.Require().Error(err)
}

func (s *StartMessengerSuite) TestMessagingIsReadSafelyWhileStopping() {
	s.svc.messaging = &fakeMessaging{}
	api := NewPublicAPI(s.svc)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				_ = api.ConnectionStatus()
			}
		}()
	}
	s.Require().NoError(s.svc.Stop())
	wg.Wait()
	s.Require().Nil(s.svc.currentMessaging())
}

func (s *StartMessengerSuite) TestTheMessagingReadsWithoutAMessagingLayerDoNotPanic() {
	api := NewPublicAPI(s.svc)

	s.Require().NotPanics(func() { s.Require().Empty(s.svc.Metrics()) })
	s.Require().NotPanics(func() { s.Require().Equal(messagingtypes.TrafficReport{}, api.GetTrafficReport()) })
	s.Require().NotPanics(api.ResetTrafficStats)
	s.Require().NotPanics(func() { s.Require().Empty(api.PeerID()) })
}

func (s *StartMessengerSuite) TestAFailedMessengerShutdownStillEndsTheStartedSession() {
	messaging := &fakeMessaging{}
	s.svc.messaging = messaging
	s.svc.messengerSeam = &fakeMessenger{}
	_, err := s.svc.StartMessenger()
	s.Require().NoError(err)
	s.svc.setMessenger(&protocol.Messenger{})
	stopped := false
	messaging.onStop = func() { stopped = true }
	// Like a shutdown task failing once Shutdown closed the messenger's quit channel.
	s.svc.messengerShutdownSeam = func(*protocol.Messenger) error { return errors.New("shutdown task failed") }

	s.Require().Error(s.svc.Stop())

	s.Require().Equal(pausable.ServiceStateStopped, s.svc.PausableState(), "the dropped messenger is reported stopped")
	s.Require().Nil(s.svc.currentMessenger(), "the stopped messenger is dropped")
	s.Require().True(stopped, "the messaging layer is still torn down")
	s.Require().Nil(s.svc.currentMessaging())
	_, err = s.svc.StartMessenger()
	s.Require().Error(err, "a start doesn't report the stopped messenger as started")
}

func (s *StartMessengerSuite) TestAFailedMessengerInitKeepsTheMediaServersCommunityReaders() {
	s.svc.config.ShhextConfig.PFSEnabled = true
	s.svc.config.RootDataDir = s.T().TempDir()
	appDB, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.NoError(appDB.Close()) })
	mediaServer, err := media.NewServer(appDB, nil, nil, nil)
	s.Require().NoError(err)
	mediaServer.SetCommunityImageVersionReader(func(string) uint32 { return 7 })
	// The messenger is built, then its installations can't be read.
	s.Require().NoError(sqlite.Migrate(appDB))
	_, err = appDB.Exec(`ALTER TABLE installations RENAME TO installations_hidden`)
	s.Require().NoError(err)
	identity, err := crypto.GenerateKey()
	s.Require().NoError(err)

	err = s.svc.InitProtocol(InitProtocolParams{
		Identity:   identity,
		Account:    &multiaccounts.Account{KeyUID: "0x1"},
		AppDB:      appDB,
		HTTPServer: mediaServer,
		TimeSource: timesource.DefaultService(),
	})
	s.Require().ErrorContains(err, "installations")

	readers := mediaServer.CommunityReaders()
	s.Require().NotNil(readers.ImageVersion)
	s.Require().Equal(uint32(7), readers.ImageVersion("0x01"), "the discarded messenger's readers are not left on the shared media server")
}
