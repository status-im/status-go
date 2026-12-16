package pushnotificationclient

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/hex"
	"math/rand"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/testutils"
)

const testDeviceToken = "test-token"

type messagePersistenceFunc func(string) (*common.Message, error)

func (f messagePersistenceFunc) MessageByID(id string) (*common.Message, error) {
	return f(id)
}

func TestStopInterruptsMessageLookupRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		persistence := messagePersistenceFunc(func(string) (*common.Message, error) {
			attempts++
			return nil, common.ErrRecordNotFound
		})
		client := New(nil, nil, nil, nil, persistence)
		result := make(chan error, 1)
		client.quitWg.Go(func() {
			_, err := client.getMessage("message-id")
			result <- err
		})

		synctest.Wait()
		require.Equal(t, 1, attempts)

		started := time.Now()
		require.NoError(t, client.Stop())
		require.Zero(t, time.Since(started))
		require.ErrorIs(t, <-result, errClientStopped)
		require.Equal(t, 1, attempts)
	})
}

func TestMessageLookupRetriesWhileRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		expected := &common.Message{}
		persistence := messagePersistenceFunc(func(string) (*common.Message, error) {
			attempts++
			if attempts == 1 {
				return nil, common.ErrRecordNotFound
			}
			return expected, nil
		})
		client := New(nil, nil, nil, nil, persistence)
		defer func() { require.NoError(t, client.Stop()) }()

		started := time.Now()
		message, err := client.getMessage("message-id")
		require.NoError(t, err)
		require.Same(t, expected, message)
		require.Equal(t, 2, attempts)
		require.Equal(t, 300*time.Millisecond, time.Since(started))
	})
}

func TestStopInterruptsNotificationInfoWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := New(nil, nil, nil, nil, nil)
		result := make(chan error, 1)
		client.quitWg.Go(func() {
			result <- client.waitWhileRunning(notificationInfoWait)
		})

		synctest.Wait()
		require.Empty(t, result)

		started := time.Now()
		require.NoError(t, client.Stop())
		require.Zero(t, time.Since(started))
		require.ErrorIs(t, <-result, errClientStopped)
	})
}

type ClientSuite struct {
	suite.Suite
	persistence    *Persistence
	identity       *ecdsa.PrivateKey
	installationID string
	client         *Client
}

func TestClientSuite(t *testing.T) {
	s := new(ClientSuite)
	s.installationID = "c6ae4fde-bb65-11ea-b3de-0242ac130004"

	suite.Run(t, s)
}

func (s *ClientSuite) SetupTest() {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	s.Require().NoError(err)
	err = sqlite.Migrate(db)
	s.Require().NoError(err)

	s.persistence = NewPersistence(db)

	identity, err := crypto.GenerateKey()
	s.Require().NoError(err)
	s.identity = identity

	config := &Config{
		Identity:                   identity,
		Logger:                     testutils.MustCreateTestLogger(),
		RemoteNotificationsEnabled: true,
		InstallationID:             s.installationID,
	}

	s.client = New(s.persistence, config, nil, nil, nil)
}

// Register adds the default servers before it has built the registration: a
// registration loop started then would send the previous one.
func (s *ClientSuite) TestAddDefaultServersDoesNotStartRegistration() {
	serverKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	s.client.config.DefaultServers = []*ecdsa.PublicKey{&serverKey.PublicKey}

	_, err = s.client.addDefaultServers()
	s.Require().NoError(err)

	servers, err := s.persistence.GetServers()
	s.Require().NoError(err)
	s.Require().Len(servers, 1)
	s.Require().Nil(s.client.registrationLoopQuitChan)
}

func (s *ClientSuite) generateServerKeys(n int) []*ecdsa.PublicKey {
	keys := make([]*ecdsa.PublicKey, n)
	for i := range keys {
		key, err := crypto.GenerateKey()
		s.Require().NoError(err)
		keys[i] = &key.PublicKey
	}
	return keys
}

func (s *ClientSuite) storeServers(serverType ServerType, keys ...*ecdsa.PublicKey) {
	for _, key := range keys {
		s.Require().NoError(s.persistence.UpsertServer(&PushNotificationServer{PublicKey: key, Type: serverType, Registered: true}))
	}
}

func (s *ClientSuite) requireStoredServers(expected ...*ecdsa.PublicKey) {
	servers, err := s.persistence.GetServers()
	s.Require().NoError(err)
	actual := make([]string, len(servers))
	for i, server := range servers {
		actual[i] = types.EncodeHex(crypto.CompressPubkey(server.PublicKey))
	}
	wanted := make([]string, len(expected))
	for i, key := range expected {
		wanted[i] = types.EncodeHex(crypto.CompressPubkey(key))
	}
	s.Require().ElementsMatch(wanted, actual)
}

// An installation that registered with older default servers moves to the
// current ones and keeps the servers its user added.
func (s *ClientSuite) TestAddDefaultServersReplacesRetiredDefaults() {
	retired := s.generateServerKeys(3)
	custom := s.generateServerKeys(1)
	current := s.generateServerKeys(3)
	s.storeServers(ServerTypeDefault, retired...)
	s.storeServers(ServerTypeCustom, custom...)
	s.client.config.DefaultServers = current

	dropped, err := s.client.addDefaultServers()
	s.Require().NoError(err)

	s.requireStoredServers(append(custom, current...)...)
	s.Require().Len(dropped, len(retired))
}

// Servers registered before the type was kept on the registration response
// are stored with type 0.
func (s *ClientSuite) TestAddDefaultServersReplacesUntypedServers() {
	untyped := s.generateServerKeys(1)
	current := s.generateServerKeys(1)
	s.storeServers(0, untyped...)
	s.client.config.DefaultServers = current

	dropped, err := s.client.addDefaultServers()
	s.Require().NoError(err)

	s.requireStoredServers(current...)
	s.Require().Len(dropped, 1)
}

func (s *ClientSuite) TestRegistrationResponseKeepsServerType() {
	server := s.generateServerKeys(1)[0]
	s.storeServers(ServerTypeDefault, server)
	requestID := []byte{0xaa}
	s.client.pendingRegistrations[hex.EncodeToString(requestID)] = true

	err := s.client.HandlePushNotificationRegistrationResponse(server, &protobuf.PushNotificationRegistrationResponse{
		Success:   true,
		RequestId: requestID,
	})
	s.Require().NoError(err)

	servers, err := s.persistence.GetServers()
	s.Require().NoError(err)
	s.Require().Len(servers, 1)
	s.Require().Equal(ServerType(ServerTypeDefault), servers[0].Type)
}

func (s *ClientSuite) TestAddDefaultServersKeepsCurrentDefaults() {
	current := s.generateServerKeys(3)
	s.storeServers(ServerTypeDefault, current[0])
	s.client.config.DefaultServers = current

	dropped, err := s.client.addDefaultServers()
	s.Require().NoError(err)

	s.requireStoredServers(current[0])
	s.Require().Empty(dropped)
}

// Without a default list there is nothing to compare with, so nothing is dropped.
func (s *ClientSuite) TestAddDefaultServersWithoutDefaultsKeepsStoredServers() {
	stored := s.generateServerKeys(1)
	s.storeServers(ServerTypeDefault, stored...)

	dropped, err := s.client.addDefaultServers()
	s.Require().NoError(err)

	s.requireStoredServers(stored...)
	s.Require().Empty(dropped)
}

func (s *ClientSuite) TestBuildPushNotificationRegisterMessage() {
	mutedChatList := []string{"a", "b"}
	blockedChatList := []string{"c", "d"}

	// build chat lish hashes
	var mutedChatListHashes [][]byte
	for _, chatID := range mutedChatList {
		mutedChatListHashes = append(mutedChatListHashes, common.Shake256([]byte(chatID)))
	}
	// Build Blocked chat list hashes
	var blockedChatListHashes [][]byte
	for _, chatID := range blockedChatList {
		blockedChatListHashes = append(blockedChatListHashes, common.Shake256([]byte(chatID)))
	}

	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contactIDs := []*ecdsa.PublicKey{&contactKey.PublicKey}

	options := &RegistrationOptions{
		ContactIDs:     contactIDs,
		MutedChatIDs:   mutedChatList,
		BlockedChatIDs: blockedChatList,
	}

	// Set random generator for uuid
	var seed int64 = 1
	uuid.SetRand(rand.New(rand.NewSource(seed))) //nolint:gosec // test data, weak randomness is fine

	// Get token
	expectedUUID := uuid.New().String()

	// Reset random generator
	uuid.SetRand(rand.New(rand.NewSource(seed))) //nolint:gosec // test data, weak randomness is fine

	s.client.deviceToken = testDeviceToken
	// Set reader
	s.client.reader = bytes.NewReader([]byte(expectedUUID))

	registration := &protobuf.PushNotificationRegistration{
		Version:         1,
		AccessToken:     expectedUUID,
		DeviceToken:     testDeviceToken,
		InstallationId:  s.installationID,
		Enabled:         true,
		MutedChatList:   mutedChatListHashes,
		BlockedChatList: blockedChatListHashes,
	}

	actualMessage, err := s.client.buildPushNotificationRegistrationMessage(options)
	s.Require().NoError(err)

	s.Require().Equal(registration, actualMessage)
}

func (s *ClientSuite) TestBuildPushNotificationRegisterMessageAllowFromContactsOnly() {
	mutedChatList := []string{"a", "b"}
	publicChatList := []string{"c", "d"}
	blockedChatList := []string{"e", "f"}

	// build muted chat lish hashes
	var mutedChatListHashes [][]byte
	for _, chatID := range mutedChatList {
		mutedChatListHashes = append(mutedChatListHashes, common.Shake256([]byte(chatID)))
	}

	// build blocked chat lish hashes
	var blockedChatListHashes [][]byte
	for _, chatID := range blockedChatList {
		blockedChatListHashes = append(blockedChatListHashes, common.Shake256([]byte(chatID)))
	}

	// build public chat lish hashes
	var publicChatListHashes [][]byte
	for _, chatID := range publicChatList {
		publicChatListHashes = append(publicChatListHashes, common.Shake256([]byte(chatID)))
	}

	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contactIDs := []*ecdsa.PublicKey{&contactKey.PublicKey}
	options := &RegistrationOptions{
		ContactIDs:     contactIDs,
		MutedChatIDs:   mutedChatList,
		BlockedChatIDs: blockedChatList,
		PublicChatIDs:  publicChatList,
	}

	// Set random generator for uuid
	var seed int64 = 1
	uuid.SetRand(rand.New(rand.NewSource(seed))) //nolint:gosec // test data, weak randomness is fine

	// Get token
	expectedUUID := uuid.New().String()

	// set up reader
	reader := bytes.NewReader([]byte(expectedUUID))

	sharedKey, err := crypto.GenerateSharedKey(s.identity, &contactKey.PublicKey)
	s.Require().NoError(err)
	// build encrypted token
	encryptedToken, err := encryptAccessToken([]byte(expectedUUID), sharedKey, reader)
	s.Require().NoError(err)

	// Reset random generator
	uuid.SetRand(rand.New(rand.NewSource(seed))) //nolint:gosec // test data, weak randomness is fine

	s.client.config.AllowFromContactsOnly = true
	s.client.deviceToken = testDeviceToken
	// Set reader
	s.client.reader = bytes.NewReader([]byte(expectedUUID))

	registration := &protobuf.PushNotificationRegistration{
		Version:                 1,
		AccessToken:             expectedUUID,
		DeviceToken:             testDeviceToken,
		InstallationId:          s.installationID,
		AllowFromContactsOnly:   true,
		Enabled:                 true,
		BlockedChatList:         blockedChatListHashes,
		MutedChatList:           mutedChatListHashes,
		AllowedKeyList:          [][]byte{encryptedToken},
		AllowedMentionsChatList: publicChatListHashes,
	}

	actualMessage, err := s.client.buildPushNotificationRegistrationMessage(options)
	s.Require().NoError(err)

	s.Require().Equal(registration, actualMessage)
}

func (s *ClientSuite) TestHandleMessageScheduled() {
	messageID := []byte("message-id")
	chatID := "chat-id"
	installationID1 := "1"
	installationID2 := "2"
	rawMessage := &common.RawMessage{
		ID:                   types.EncodeHex(messageID),
		SendPushNotification: true,
		LocalChatID:          chatID,
	}

	event := &common.ScheduledMessageEvent{
		RawMessage: rawMessage,
	}

	s.Require().NoError(s.client.handleMessageScheduled(event))

	key1, err := crypto.GenerateKey()
	s.Require().NoError(err)

	// First time, should notify
	response, err := s.client.shouldNotifyOn(&key1.PublicKey, installationID1, messageID)
	s.Require().NoError(err)
	s.Require().True(response)

	// Save notification
	s.Require().NoError(s.client.notifiedOn(&key1.PublicKey, installationID1, messageID, chatID, protobuf.PushNotification_MESSAGE))

	// Second time, should not notify
	response, err = s.client.shouldNotifyOn(&key1.PublicKey, installationID1, messageID)
	s.Require().NoError(err)
	s.Require().False(response)

	// Different installationID
	response, err = s.client.shouldNotifyOn(&key1.PublicKey, installationID2, messageID)
	s.Require().NoError(err)
	s.Require().True(response)

	key2, err := crypto.GenerateKey()
	s.Require().NoError(err)
	// different key, should notify
	response, err = s.client.shouldNotifyOn(&key2.PublicKey, installationID1, messageID)
	s.Require().NoError(err)
	s.Require().True(response)

	// non tracked message id
	response, err = s.client.shouldNotifyOn(&key1.PublicKey, installationID1, []byte("not-existing"))
	s.Require().NoError(err)
	s.Require().False(response)
}

func (s *ClientSuite) TestShouldRefreshToken() {
	key1, err := crypto.GenerateKey()
	s.Require().NoError(err)
	key2, err := crypto.GenerateKey()
	s.Require().NoError(err)
	key3, err := crypto.GenerateKey()
	s.Require().NoError(err)
	key4, err := crypto.GenerateKey()
	s.Require().NoError(err)

	// Contacts are added
	s.Require().False(s.client.shouldRefreshToken([]*ecdsa.PublicKey{&key1.PublicKey, &key2.PublicKey}, []*ecdsa.PublicKey{&key1.PublicKey, &key2.PublicKey, &key3.PublicKey, &key4.PublicKey}, true, true))

	// everything the same
	s.Require().False(s.client.shouldRefreshToken([]*ecdsa.PublicKey{&key1.PublicKey, &key2.PublicKey}, []*ecdsa.PublicKey{&key2.PublicKey, &key1.PublicKey}, true, true))

	// A contact is removed
	s.Require().True(s.client.shouldRefreshToken([]*ecdsa.PublicKey{&key1.PublicKey, &key2.PublicKey}, []*ecdsa.PublicKey{&key2.PublicKey}, true, true))

	// allow from contacts only is disabled
	s.Require().False(s.client.shouldRefreshToken([]*ecdsa.PublicKey{&key1.PublicKey, &key2.PublicKey}, []*ecdsa.PublicKey{&key2.PublicKey, &key1.PublicKey}, true, false))

	// allow from contacts only is enabled
	s.Require().True(s.client.shouldRefreshToken([]*ecdsa.PublicKey{&key1.PublicKey, &key2.PublicKey}, []*ecdsa.PublicKey{&key2.PublicKey, &key1.PublicKey}, false, true))
}

func (s *ClientSuite) TestHandleMessageScheduledFromPairedDevice() {
	messageID := []byte("message-id")
	installationID1 := "1"

	// Should return nil
	response, err := s.client.shouldNotifyOn(&s.identity.PublicKey, installationID1, messageID)
	s.Require().NoError(err)
	s.Require().False(response)
}
