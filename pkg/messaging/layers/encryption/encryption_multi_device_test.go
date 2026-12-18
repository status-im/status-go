package encryption

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"testing"

	bindata "github.com/status-im/migrate/v4/source/go_bindata"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/instrumentation/trace"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption/migrations"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption/multidevice"
)

const (
	aliceUser = "alice"
	bobUser   = "bob"
)

func TestEncryptionServiceMultiDeviceSuite(t *testing.T) {
	suite.Run(t, new(EncryptionServiceMultiDeviceSuite))
}

type serviceAndKey struct {
	services []*Protocol
	key      *ecdsa.PrivateKey
}

type EncryptionServiceMultiDeviceSuite struct {
	suite.Suite
	services map[string]*serviceAndKey
	logger   *zap.Logger
}

func setupUser(user string, s *EncryptionServiceMultiDeviceSuite, n int) error {
	key, err := crypto.GenerateKey()
	if err != nil {
		return err
	}

	s.services[user] = &serviceAndKey{
		key:      key,
		services: make([]*Protocol, n),
	}

	for i := 0; i < n; i++ {
		installationID := fmt.Sprintf("%s%d", user, i+1)

		db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
			{
				Names:     migrations.AssetNames(),
				AssetFunc: migrations.Asset,
			},
		}))
		if err != nil {
			return err
		}

		protocol := New(
			NewSQLitePersistence(db),
			installationID,
			s.logger.With(zap.String("user", user)),
			trace.NewNoopTracer(),
		)
		s.services[user].services[i] = protocol
	}

	return nil
}

func (s *EncryptionServiceMultiDeviceSuite) SetupTest() {
	s.logger = testutils.MustCreateTestLogger()

	s.services = make(map[string]*serviceAndKey)
	err := setupUser(aliceUser, s, 4)
	s.Require().NoError(err)

	err = setupUser(bobUser, s, 4)
	s.Require().NoError(err)
}

func (s *EncryptionServiceMultiDeviceSuite) TearDownTest() {
	_ = s.logger.Sync()
}

func (s *EncryptionServiceMultiDeviceSuite) TestProcessPublicBundle() {
	aliceKey := s.services[aliceUser].key

	alice2Bundle, err := s.services[aliceUser].services[1].GetBundle(aliceKey)
	s.Require().NoError(err)

	alice2IdentityPK, err := ExtractIdentity(alice2Bundle)
	s.Require().NoError(err)

	alice2Identity := fmt.Sprintf("0x%x", crypto.FromECDSAPub(alice2IdentityPK))

	alice3Bundle, err := s.services[aliceUser].services[2].GetBundle(aliceKey)
	s.Require().NoError(err)

	alice3IdentityPK, err := ExtractIdentity(alice2Bundle)
	s.Require().NoError(err)

	alice3Identity := fmt.Sprintf("0x%x", crypto.FromECDSAPub(alice3IdentityPK))

	// Add alice2 bundle
	response, err := s.services[aliceUser].services[0].ProcessPublicBundle(aliceKey, alice2Bundle)
	s.Require().NoError(err)
	s.Require().Equal(multidevice.Installation{
		Identity: alice2Identity,
		Version:  protocolVersion,
		ID:       "alice2",
	}, *response[0])

	// Add alice3 bundle
	response, err = s.services[aliceUser].services[0].ProcessPublicBundle(aliceKey, alice3Bundle)
	s.Require().NoError(err)
	s.Require().Equal(multidevice.Installation{
		Identity: alice3Identity,
		Version:  protocolVersion,
		ID:       "alice3",
	}, *response[0])

	// No installation is enabled
	alice1MergedBundle1, err := s.services[aliceUser].services[0].GetBundle(aliceKey)
	s.Require().NoError(err)

	s.Require().Equal(1, len(alice1MergedBundle1.GetSignedPreKeys()))
	s.Require().NotNil(alice1MergedBundle1.GetSignedPreKeys()["alice1"])

	// We enable the installations
	err = s.services[aliceUser].services[0].EnableInstallation(&aliceKey.PublicKey, "alice2")
	s.Require().NoError(err)

	err = s.services[aliceUser].services[0].EnableInstallation(&aliceKey.PublicKey, "alice3")
	s.Require().NoError(err)

	alice1MergedBundle2, err := s.services[aliceUser].services[0].GetBundle(aliceKey)
	s.Require().NoError(err)

	// We get back a bundle with all the installations
	s.Require().Equal(3, len(alice1MergedBundle2.GetSignedPreKeys()))
	s.Require().NotNil(alice1MergedBundle2.GetSignedPreKeys()["alice1"])
	s.Require().NotNil(alice1MergedBundle2.GetSignedPreKeys()["alice2"])
	s.Require().NotNil(alice1MergedBundle2.GetSignedPreKeys()["alice3"])

	// We disable the installations
	err = s.services[aliceUser].services[0].DisableInstallation(&aliceKey.PublicKey, "alice2")
	s.Require().NoError(err)

	alice1MergedBundle3, err := s.services[aliceUser].services[0].GetBundle(aliceKey)
	s.Require().NoError(err)

	// We get back a bundle with all the installations
	s.Require().Equal(2, len(alice1MergedBundle3.GetSignedPreKeys()))
	s.Require().NotNil(alice1MergedBundle3.GetSignedPreKeys()["alice1"])
	s.Require().NotNil(alice1MergedBundle3.GetSignedPreKeys()["alice3"])
}

func (s *EncryptionServiceMultiDeviceSuite) TestOwnBundleActivityOnlyUpdatesSender() {
	key := s.services[aliceUser].key
	receiver := s.services[aliceUser].services[0]
	sender := s.services[aliceUser].services[1]
	other := s.services[aliceUser].services[2]

	senderBundle, err := sender.GetBundle(key)
	s.Require().NoError(err)
	otherBundle, err := other.GetBundle(key)
	s.Require().NoError(err)
	_, err = receiver.ProcessPublicBundle(key, senderBundle)
	s.Require().NoError(err)
	_, err = receiver.ProcessPublicBundle(key, otherBundle)
	s.Require().NoError(err)
	_, err = sender.ProcessPublicBundle(key, otherBundle)
	s.Require().NoError(err)
	s.Require().NoError(sender.EnableInstallation(&key.PublicKey, "alice3"))

	older, err := sender.BuildPublicMessage(key, []byte("older"))
	s.Require().NoError(err)
	newer, err := sender.BuildPublicMessage(key, []byte("newer"))
	s.Require().NoError(err)
	s.Require().Greater(newer.Message.Bundles[0].Timestamp, older.Message.Bundles[0].Timestamp)
	s.Require().Contains(newer.Message.Bundles[0].SignedPreKeys, "alice3")

	response, err := receiver.HandleMessage(context.Background(), key, &key.PublicKey, newer.Message, nil)
	s.Require().NoError(err)
	s.Require().Equal(newer.Message.Bundles[0].Timestamp, response.OwnInstallationTimestamp)
	_, err = receiver.HandleMessage(context.Background(), key, &key.PublicKey, older.Message, nil)
	s.Require().NoError(err)

	installations, err := receiver.GetOurInstallations(&key.PublicKey)
	s.Require().NoError(err)
	timestamps := make(map[string]int64)
	for _, installation := range installations {
		timestamps[installation.ID] = installation.Timestamp
	}
	s.Require().Equal(newer.Message.Bundles[0].Timestamp, timestamps["alice2"])
	s.Require().Equal(otherBundle.Timestamp, timestamps["alice3"])

	foreignEnvelope, err := sender.BuildPublicMessage(key, []byte("foreign"))
	s.Require().NoError(err)
	s.Require().Greater(foreignEnvelope.Message.Bundles[0].Timestamp, newer.Message.Bundles[0].Timestamp)
	response, err = receiver.HandleMessage(context.Background(), key, &s.services[bobUser].key.PublicKey, foreignEnvelope.Message, nil)
	s.Require().NoError(err)
	s.Require().Zero(response.OwnInstallationTimestamp)
	installations, err = receiver.GetOurInstallations(&key.PublicKey)
	s.Require().NoError(err)
	for _, installation := range installations {
		s.Require().Equal(timestamps[installation.ID], installation.Timestamp)
	}
}

func (s *EncryptionServiceMultiDeviceSuite) TestProcessPublicBundleOutOfOrder() {
	aliceKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	// Alice1 creates a bundle
	alice1Bundle, err := s.services[aliceUser].services[0].GetBundle(aliceKey)
	s.Require().NoError(err)

	// Alice2 Receives the bundle
	_, err = s.services[aliceUser].services[1].ProcessPublicBundle(aliceKey, alice1Bundle)
	s.Require().NoError(err)

	// Alice2 Creates a Bundle
	_, err = s.services[aliceUser].services[1].GetBundle(aliceKey)
	s.Require().NoError(err)

	// We enable the installation
	err = s.services[aliceUser].services[1].EnableInstallation(&aliceKey.PublicKey, "alice1")
	s.Require().NoError(err)

	// It should contain both bundles
	alice2MergedBundle1, err := s.services[aliceUser].services[1].GetBundle(aliceKey)
	s.Require().NoError(err)

	s.Require().NotNil(alice2MergedBundle1.GetSignedPreKeys()["alice1"])
	s.Require().NotNil(alice2MergedBundle1.GetSignedPreKeys()["alice2"])
}

func pairDevices(s *serviceAndKey, target int) error {
	device := s.services[target]
	for i := 0; i < len(s.services); i++ {
		b, err := s.services[i].GetBundle(s.key)

		if err != nil {
			return err
		}

		_, err = device.ProcessPublicBundle(s.key, b)
		if err != nil {
			return err
		}

		err = device.EnableInstallation(&s.key.PublicKey, s.services[i].encryptor.config.InstallationID)
		if err != nil {
			return nil
		}
	}
	return nil
}

func (s *EncryptionServiceMultiDeviceSuite) TestMaxDevices() {
	err := pairDevices(s.services[aliceUser], 0)
	s.Require().NoError(err)
	alice1 := s.services[aliceUser].services[0]
	bob1 := s.services[bobUser].services[0]
	aliceKey := s.services[aliceUser].key
	bobKey := s.services[bobUser].key

	// Check bundle is ok
	// No installation is enabled
	aliceBundle, err := alice1.GetBundle(aliceKey)
	s.Require().NoError(err)

	// Check all installations are correctly working, and that the oldest device is not there
	preKeys := aliceBundle.GetSignedPreKeys()
	s.Require().Equal(3, len(preKeys))
	s.Require().NotNil(preKeys["alice1"])
	// alice2 being the oldest device is rotated out, as we reached the maximum
	s.Require().Nil(preKeys["alice2"])
	s.Require().NotNil(preKeys["alice3"])
	s.Require().NotNil(preKeys["alice4"])

	// We propagate this to bob
	_, err = bob1.ProcessPublicBundle(bobKey, aliceBundle)
	s.Require().NoError(err)

	// Bob sends a message to alice
	msg, err := bob1.BuildEncryptedMessage(bobKey, &aliceKey.PublicKey, []byte("test"))
	s.Require().NoError(err)
	payload := msg.Message.GetEncryptedMessage()
	s.Require().Equal(3, len(payload))
	s.Require().NotNil(payload["alice1"])
	s.Require().NotNil(payload["alice3"])
	s.Require().NotNil(payload["alice4"])

	// We disable the last installation
	err = s.services[aliceUser].services[0].DisableInstallation(&aliceKey.PublicKey, "alice4")
	s.Require().NoError(err)

	// We check the bundle is updated
	aliceBundle, err = alice1.GetBundle(aliceKey)
	s.Require().NoError(err)

	// Check all installations are there
	preKeys = aliceBundle.GetSignedPreKeys()
	s.Require().Equal(3, len(preKeys))
	s.Require().NotNil(preKeys["alice1"])
	s.Require().NotNil(preKeys["alice2"])
	s.Require().NotNil(preKeys["alice3"])
	// alice4 is disabled at this point, alice2 is back in
	s.Require().Nil(preKeys["alice4"])

	// We propagate this to bob
	_, err = bob1.ProcessPublicBundle(bobKey, aliceBundle)
	s.Require().NoError(err)

	// Bob sends a message to alice
	msg, err = bob1.BuildEncryptedMessage(bobKey, &aliceKey.PublicKey, []byte("test"))
	s.Require().NoError(err)
	payload = msg.Message.GetEncryptedMessage()
	s.Require().Equal(3, len(payload))
	s.Require().NotNil(payload["alice1"])
	s.Require().NotNil(payload["alice2"])
	s.Require().NotNil(payload["alice3"])
}

func (s *EncryptionServiceMultiDeviceSuite) TestMaxDevicesRefreshedBundle() {
	alice1 := s.services[aliceUser].services[0]
	alice2 := s.services[aliceUser].services[1]
	alice3 := s.services[aliceUser].services[2]
	alice4 := s.services[aliceUser].services[3]
	bob1 := s.services[bobUser].services[0]
	bobKey := s.services[bobUser].key
	aliceKey := s.services[aliceUser].key

	// We create alice bundles, in order
	alice1Bundle, err := alice1.GetBundle(aliceKey)
	s.Require().NoError(err)

	alice2Bundle, err := alice2.GetBundle(aliceKey)
	s.Require().NoError(err)

	alice3Bundle, err := alice3.GetBundle(aliceKey)
	s.Require().NoError(err)

	alice4Bundle, err := alice4.GetBundle(aliceKey)
	s.Require().NoError(err)

	// We send all the bundles to bob
	_, err = bob1.ProcessPublicBundle(bobKey, alice1Bundle)
	s.Require().NoError(err)

	_, err = bob1.ProcessPublicBundle(bobKey, alice2Bundle)
	s.Require().NoError(err)

	_, err = bob1.ProcessPublicBundle(bobKey, alice3Bundle)
	s.Require().NoError(err)

	_, err = bob1.ProcessPublicBundle(bobKey, alice4Bundle)
	s.Require().NoError(err)

	// Bob sends a message to alice
	msg1, err := bob1.BuildEncryptedMessage(bobKey, &aliceKey.PublicKey, []byte("test"))
	s.Require().NoError(err)
	payload := msg1.Message.GetEncryptedMessage()
	s.Require().Equal(3, len(payload))
	// Alice1 is the oldest bundle and is rotated out
	// as we send maximum to 3 devices
	s.Require().Nil(payload["alice1"])
	s.Require().NotNil(payload["alice2"])
	s.Require().NotNil(payload["alice3"])
	s.Require().NotNil(payload["alice4"])

	// We send a message to bob from alice1, the timestamp should be refreshed
	msg2, err := alice1.BuildEncryptedMessage(aliceKey, &bobKey.PublicKey, []byte("test"))
	s.Require().NoError(err)

	alice1Bundle = msg2.Message.GetBundles()[0]

	// Bob processes the bundle
	_, err = bob1.ProcessPublicBundle(bobKey, alice1Bundle)
	s.Require().NoError(err)

	// Bob sends a message to alice
	msg3, err := bob1.BuildEncryptedMessage(bobKey, &aliceKey.PublicKey, []byte("test"))
	s.Require().NoError(err)
	payload = msg3.Message.GetEncryptedMessage()
	s.Require().Equal(3, len(payload))
	// Alice 1 is added back to the list of active devices
	s.Require().NotNil(payload["alice1"])
	// Alice 2 is rotated out as the oldest device in terms of activity
	s.Require().Nil(payload["alice2"])
	// Alice 3, 4 are still in
	s.Require().NotNil(payload["alice3"])
	s.Require().NotNil(payload["alice4"])
}

// A freshly paired installation has no prekey bundle yet, so nothing can be
// encrypted for it. The message must not be reported as built, otherwise it
// is sent as an empty envelope and silently dropped by the receiver.
func (s *EncryptionServiceMultiDeviceSuite) TestBuildInstallationMessageWithoutBundle() {
	aliceKey := s.services[aliceUser].key
	alice1 := s.services[aliceUser].services[0]
	alice2 := s.services[aliceUser].services[1]

	installation := &multidevice.Installation{ID: "alice2", Version: protocolVersion}
	payload := []byte("sync-setting")

	// Alice1 only knows about alice2's installation id, not its bundle
	spec, err := alice1.BuildInstallationMessage(aliceKey, []*multidevice.Installation{installation}, payload)
	s.Require().Error(err)
	s.Require().Nil(spec)

	// Once the bundle arrives the same message can be built
	alice2Bundle, err := alice2.GetBundle(aliceKey)
	s.Require().NoError(err)
	_, err = alice1.ProcessPublicBundle(aliceKey, alice2Bundle)
	s.Require().NoError(err)
	s.Require().NoError(alice1.EnableInstallation(&aliceKey.PublicKey, "alice2"))

	spec, err = alice1.BuildInstallationMessage(aliceKey, []*multidevice.Installation{installation}, payload)
	s.Require().NoError(err)
	s.Require().NotNil(spec.Message.GetEncryptedMessage()["alice2"])
}

// The legacy self-send path queues a single message for several devices, and
// one ACK marks it delivered for all of them. A build that omits a device
// would therefore lose the message for it.
func (s *EncryptionServiceMultiDeviceSuite) TestBuildInstallationMessagePartialBundles() {
	aliceKey := s.services[aliceUser].key
	alice1 := s.services[aliceUser].services[0]

	installations := []*multidevice.Installation{
		{ID: "alice2", Version: protocolVersion},
		{ID: "alice3", Version: protocolVersion},
	}
	payload := []byte("sync-setting")

	receiveBundle := func(i int, id string) {
		bundle, err := s.services[aliceUser].services[i].GetBundle(aliceKey)
		s.Require().NoError(err)
		_, err = alice1.ProcessPublicBundle(aliceKey, bundle)
		s.Require().NoError(err)
		s.Require().NoError(alice1.EnableInstallation(&aliceKey.PublicKey, id))
	}

	receiveBundle(1, "alice2")

	first, err := alice1.BuildInstallationMessage(aliceKey, installations[:1], payload)
	s.Require().NoError(err)
	firstHeader := first.Message.GetEncryptedMessage()["alice2"].GetDRHeader()
	s.Require().NotNil(firstHeader)

	spec, err := alice1.BuildInstallationMessage(aliceKey, installations, payload)
	s.Require().ErrorIs(err, ErrNoBundleForInstallation)
	s.Require().Nil(spec)

	receiveBundle(2, "alice3")

	spec, err = alice1.BuildInstallationMessage(aliceKey, installations, payload)
	s.Require().NoError(err)
	nextHeader := spec.Message.GetEncryptedMessage()["alice2"].GetDRHeader()
	s.Require().NotNil(nextHeader)
	s.Require().Equal(firstHeader.GetN()+1, nextHeader.GetN(), "failed build must not advance the send ratchet")
	s.Require().NotNil(spec.Message.GetEncryptedMessage()["alice3"])
}
