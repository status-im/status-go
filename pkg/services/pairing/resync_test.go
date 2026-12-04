package pairing

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"

	accsmanagementtypes "github.com/status-im/status-go/internal/accounts-management/types"
	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/pkg/backend"
)

func (s *SyncDeviceSuite) startSenderServer(b *backend.StatusBackend, tmpdir string) string {
	activeAccount, err := b.GetActiveAccount()
	s.Require().NoError(err)

	config := &SenderServerConfig{
		SenderConfig: &SenderConfig{
			KeystorePath: filepath.Join(tmpdir, backend.DefaultKeystoreRelativePath, activeAccount.KeyUID),
			DeviceType:   "desktop",
			KeyUID:       activeAccount.KeyUID,
			Password:     s.password,
		},
		ServerConfig: new(ServerConfig),
	}
	configBytes, err := json.Marshal(config)
	s.Require().NoError(err)

	cs, err := StartUpSenderServer(b, string(configBytes))
	s.Require().NoError(err)
	return cs
}

func (s *SyncDeviceSuite) requireInstallationEnabled(b *backend.StatusBackend, installationID string) {
	for _, installation := range b.Messenger().Installations() {
		if installation.ID == installationID {
			s.Require().True(installation.Enabled, "Expected installation %s to be enabled because the devices were paired", installationID)
			return
		}
	}
	s.Require().Failf("installation not found", "Expected installation %s to be known because the devices were paired", installationID)
}

func (s *SyncDeviceSuite) TestResyncLoggedInDeviceOfSameProfile() {
	ctx := context.TODO()

	serverTmpDir := filepath.Join(s.tmpdir, "server")
	serverBackend := s.prepareBackendWithAccount(profileKeypairMnemonic, serverTmpDir)
	clientTmpDir := filepath.Join(s.tmpdir, "client")
	clientBackend := s.prepareBackendWithAccount(profileKeypairMnemonic, clientTmpDir)
	defer func() {
		s.Require().NoError(clientBackend.Logout())
		s.Require().NoError(serverBackend.Logout())
	}()

	clientAccount, err := clientBackend.GetActiveAccount()
	s.Require().NoError(err)
	s.Require().False(clientBackend.Messenger().HasPairedDevices(), "Expected the restored devices not to be paired yet")

	err = serverBackend.StatusNode().EnsService().API().Add(ctx, ensChainID, ensUsername)
	s.Require().NoError(err)
	const clientOnlyEnsUsername = "alice.stateofus.eth"
	err = clientBackend.StatusNode().EnsService().API().Add(ctx, ensChainID, clientOnlyEnsUsername)
	s.Require().NoError(err)

	var signalsMu sync.Mutex
	var receivedAccountEvents []Event
	signal.SetHandler(func(data []byte) {
		var envelope struct {
			Type  string `json:"type"`
			Event Event  `json:"event"`
		}
		if json.Unmarshal(data, &envelope) != nil || envelope.Type != "localPairing" || envelope.Event.Type != EventReceivedAccount {
			return
		}
		signalsMu.Lock()
		receivedAccountEvents = append(receivedAccountEvents, envelope.Event)
		signalsMu.Unlock()
	})
	defer signal.ResetHandler()

	cs := s.startSenderServer(serverBackend, serverTmpDir)
	err = StartUpResyncingClient(clientBackend, cs)
	s.Require().NoError(err)

	stillActive, err := clientBackend.GetActiveAccount()
	s.Require().NoError(err, "Expected the receiver to stay logged in because resyncing merges into the running profile")
	s.Require().Equal(clientAccount.KeyUID, stillActive.KeyUID)

	usernames, err := clientBackend.StatusNode().EnsService().API().GetEnsUsernames(ctx)
	s.Require().NoError(err)
	var names []string
	for _, u := range usernames {
		names = append(names, u.Username)
	}
	s.Require().ElementsMatch([]string{ensUsername, clientOnlyEnsUsername}, names, "Expected the sender's data to be merged while the receiver's own data is preserved")

	s.requireInstallationEnabled(clientBackend, serverBackend.InstallationID())
	s.requireInstallationEnabled(serverBackend, clientBackend.InstallationID())

	signalsMu.Lock()
	s.Require().NotEmpty(receivedAccountEvents)
	for _, event := range receivedAccountEvents {
		data, err := json.Marshal(event.Data)
		s.Require().NoError(err)
		var accountData AccountData
		s.Require().NoError(json.Unmarshal(data, &accountData))
		s.Require().Empty(accountData.Password, "Expected no password in the event because a logged in receiver doesn't store the account")
		s.Require().Empty(accountData.ChatKey)
	}
	signalsMu.Unlock()

	// Already paired devices can resync again with a new connection string.
	cs = s.startSenderServer(serverBackend, serverTmpDir)
	err = StartUpResyncingClient(clientBackend, cs)
	s.Require().NoError(err, "Expected an already paired device to be able to resync")
	s.requireInstallationEnabled(clientBackend, serverBackend.InstallationID())
}

func (s *SyncDeviceSuite) TestLoggedInBootstrapAndResyncUseDifferentKeypairModes() {
	serverDir := filepath.Join(s.tmpdir, "server")
	sender := s.prepareBackendWithAccount(profileKeypairMnemonic, serverDir)
	defer func() { s.Require().NoError(sender.Logout()) }()

	saveKeypair := func(b *backend.StatusBackend, clock uint64, name string, coldWallet accsmanagementtypes.ColdWalletType) string {
		db, err := accounts.NewDB(b.StatusNode().GetAppDB())
		s.Require().NoError(err)
		keypair, _, _, err := accounts.GetSeedImportedKeypair1ForTest()
		s.Require().NoError(err)
		keypair.Clock = clock
		keypair.Name = name
		keypair.ColdWallet = coldWallet
		for _, account := range keypair.Accounts {
			account.Clock = clock
			account.Operable = accsmanagementtypes.AccountFullyOperable
		}
		s.Require().NoError(db.SaveOrUpdateKeypair(keypair))
		return keypair.KeyUID
	}

	const senderName = "Updated on sender"
	keyUID := saveKeypair(sender, 2, senderName, accsmanagementtypes.ColdWalletTypeStatusKeycard)

	for _, tc := range []struct {
		name           string
		receive        func(*backend.StatusBackend, string, string) error
		wantColdWallet accsmanagementtypes.ColdWalletType
	}{
		{
			name: "bootstrap",
			receive: func(receiver *backend.StatusBackend, cs, dir string) error {
				return StartUpReceivingClient(receiver, cs, &ReceiverClientConfig{
					ReceiverConfig: &ReceiverConfig{
						CreateAccount: &requests.CreateAccount{RootDataDir: dir},
					},
					ClientConfig: new(ClientConfig),
				})
			},
			wantColdWallet: accsmanagementtypes.ColdWalletTypeStatusKeycard,
		},
		{
			name: "resync",
			receive: func(receiver *backend.StatusBackend, cs, _ string) error {
				return StartUpResyncingClient(receiver, cs)
			},
			wantColdWallet: accsmanagementtypes.ColdWalletTypeNone,
		},
	} {
		s.Run(tc.name, func() {
			receiverDir := filepath.Join(s.tmpdir, tc.name)
			receiver := s.prepareBackendWithAccount(profileKeypairMnemonic, receiverDir)
			defer func() { s.Require().NoError(receiver.Logout()) }()
			saveKeypair(receiver, 1, "Receiver copy", accsmanagementtypes.ColdWalletTypeNone)
			db, err := accounts.NewDB(receiver.StatusNode().GetAppDB())
			s.Require().NoError(err)
			s.Require().NoError(db.SaveSettingField(settings.AutoApplyKeypairMigrations, false))

			s.Require().NoError(tc.receive(receiver, s.startSenderServer(sender, serverDir), receiverDir))

			keypair, err := db.GetKeypairByKeyUID(keyUID)
			s.Require().NoError(err)
			s.Require().Equal(senderName, keypair.Name)
			s.Require().Equal(tc.wantColdWallet, keypair.ColdWallet)
		})
	}
}

func (s *SyncDeviceSuite) TestResyncRejectsDifferentProfileBeforeTransfer() {
	serverTmpDir := filepath.Join(s.tmpdir, "server")
	serverBackend := s.prepareBackendWithAccount(profileKeypairMnemonic, serverTmpDir)
	clientTmpDir := filepath.Join(s.tmpdir, "client")
	clientBackend := s.prepareBackendWithAccount(profileKeypairMnemonic1, clientTmpDir)
	defer func() {
		s.Require().NoError(clientBackend.Logout())
		s.Require().NoError(serverBackend.Logout())
	}()

	cs := s.startSenderServer(serverBackend, serverTmpDir)
	err := StartUpResyncingClient(clientBackend, cs)
	s.Require().ErrorIs(err, ErrResyncDifferentProfile)
	s.Require().Equal(ResyncErrorCodeDifferentProfile, ResyncErrorCodeFor(err))
	s.Require().False(clientBackend.Messenger().HasPairedDevices(), "Expected nothing to be paired with a different profile")
}

func (s *SyncDeviceSuite) TestResyncRejectsDifferentProfileFromSenderWithoutKeyUID() {
	serverTmpDir := filepath.Join(s.tmpdir, "server")
	serverBackend := s.prepareBackendWithAccount(profileKeypairMnemonic, serverTmpDir)
	clientTmpDir := filepath.Join(s.tmpdir, "client")
	clientBackend := s.prepareBackendWithAccount(profileKeypairMnemonic1, clientTmpDir)
	defer func() {
		s.Require().NoError(clientBackend.Logout())
		s.Require().NoError(serverBackend.Logout())
	}()

	// Older senders don't advertise their keyUID in the connection string.
	cp := new(ConnectionParams)
	s.Require().NoError(cp.FromString(s.startSenderServer(serverBackend, serverTmpDir)))
	cp.keyUID = ""

	err := StartUpResyncingClient(clientBackend, cp.ToString())
	s.Require().ErrorIs(err, ErrLoggedInKeyUIDConflict)
	s.Require().Equal(ResyncErrorCodeDifferentProfile, ResyncErrorCodeFor(err))
	s.Require().False(clientBackend.Messenger().HasPairedDevices(), "Expected nothing to be paired with a different profile")
}

func (s *SyncDeviceSuite) TestResyncRejectsOwnConnectionString() {
	tmpDir := filepath.Join(s.tmpdir, "device")
	b := s.prepareBackendWithAccount(profileKeypairMnemonic, tmpDir)
	defer func() {
		s.Require().NoError(b.Logout())
	}()

	err := StartUpResyncingClient(b, s.startSenderServer(b, tmpDir))
	s.Require().ErrorIs(err, ErrResyncSameDevice)
	s.Require().Equal(ResyncErrorCodeSameDevice, ResyncErrorCodeFor(err))
}

func (s *SyncDeviceSuite) TestResyncRequiresLoggedInAccount() {
	serverTmpDir := filepath.Join(s.tmpdir, "server")
	serverBackend := s.prepareBackendWithAccount(profileKeypairMnemonic, serverTmpDir)
	defer func() {
		s.Require().NoError(serverBackend.Logout())
	}()

	clientBackend := s.prepareBackendWithoutAccount(filepath.Join(s.tmpdir, "client"))
	err := StartUpResyncingClient(clientBackend, s.startSenderServer(serverBackend, serverTmpDir))
	s.Require().ErrorIs(err, ErrResyncNotLoggedIn)
	s.Require().Equal(ResyncErrorCodeNotLoggedIn, ResyncErrorCodeFor(err))
}
