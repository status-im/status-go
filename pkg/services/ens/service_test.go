package ens

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"

	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/params"
	ac "github.com/status-im/status-go/pkg/services/wallet/activity/common"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker"
	"github.com/status-im/status-go/pkg/services/wallet/responses"
	"github.com/status-im/status-go/pkg/services/wallet/router/sendtype"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

const testChainID = 31337

func setupTestService(t *testing.T) (*Service, func()) {
	api, cleanup := setupTestAPI(t)
	settingsDB, err := settings.MakeNewDB(api.db.db)
	require.NoError(t, err)
	networks := json.RawMessage(`[]`)
	require.NoError(t, settingsDB.CreateSettings(settings.Settings{
		Address:           types.HexToAddress("0xdC540f3745Ff2964AFC1171a5A0DD726d1F6B472"),
		CurrentNetwork:    "mainnet_rpc",
		DappsAddress:      types.HexToAddress("0xD1300f99fDF7346986CbC766903245087394ecd0"),
		InstallationID:    "installation-id",
		KeyUID:            "0x4e8129f3edfc004875be17bf468a784098a9f69b53c095be1f52deff286935ab",
		Name:              "test",
		Networks:          &networks,
		PhotoPath:         "photo",
		PublicKey:         "0x01",
		WalletRootAddress: types.HexToAddress("0x3B591fd819F86D0A6a2EF2Bcb94f77807a7De1a6"),
	}, params.NodeConfig{}))
	s := &Service{api: api, settings: settingsDB, logger: zap.NewNop()}
	api.syncUserDetailFunc = &s.syncUserDetailFunc
	return s, cleanup
}

func preferredName(t *testing.T, s *Service) string {
	name, err := s.settings.ENSName()
	require.NoError(t, err)
	return name
}

func recordSyncs(s *Service) *[]UsernameDetail {
	synced := &[]UsernameDetail{}
	s.Init(func(_ context.Context, ud *UsernameDetail) error {
		*synced = append(*synced, *ud)
		return nil
	})
	return synced
}

func statusChanged(t *testing.T, sendType sendtype.SendType, username string, status ac.TxStatus) walletevent.Event {
	return statusChangedWithKey(t, sendType, username, "", status)
}

func statusChangedWithKey(t *testing.T, sendType sendtype.SendType, username, publicKey string, status ac.TxStatus) walletevent.Event {
	return statusChangedOn(t, testChainID, sendType, username, publicKey, status)
}

// ownPublicKey is the chat key setupTestService saves in the settings.
const ownPublicKey = "0x01"

// statusChangedOn builds a status change of a tx sent for publicKey, or for the
// user's own key when publicKey is empty.
func statusChangedOn(t *testing.T, chainID uint64, sendType sendtype.SendType, username, publicKey string, status ac.TxStatus) walletevent.Event {
	if publicKey == "" {
		publicKey = ownPublicKey
	}
	return statusChangedFor(t, chainID, sendType, username, publicKey, status)
}

func statusChangedFor(t *testing.T, chainID uint64, sendType sendtype.SendType, username, publicKey string, status ac.TxStatus) walletevent.Event {
	payload := pendingtxtracker.StatusChangedPayload{
		TxIdentity: pendingtxtracker.TxIdentity{ChainID: walletCommon.ChainID(chainID), Hash: eth.HexToHash("0x01")},
		TxDetails: pendingtxtracker.TxDetails{
			SendDetails: &responses.SendDetails{SendType: int(sendType), Username: username, PublicKey: publicKey},
		},
		Status: status,
	}
	message, err := json.Marshal(payload)
	require.NoError(t, err)
	return walletevent.Event{Type: pendingtxtracker.EventPendingTransactionStatusChanged, Message: string(message)}
}

func savedUsernames(t *testing.T, s *Service) []string {
	details, err := s.api.GetEnsUsernames(context.Background())
	require.NoError(t, err)
	names := []string{}
	for _, d := range details {
		names = append(names, d.Username)
	}
	return names
}

func TestConfirmedRegistrationSavesStatusUsername(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	synced := recordSyncs(s)

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success))

	require.Equal(t, []string{"alice.stateofus.eth"}, savedUsernames(t, s))
	require.Len(t, *synced, 1)
	require.Equal(t, uint64(testChainID), (*synced)[0].ChainID)
	require.False(t, (*synced)[0].Removed)
}

func TestConfirmedSetPubKeySavesFullName(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)

	s.handleWalletEvent(statusChanged(t, sendtype.ENSSetPubKey, "alice.eth", ac.Success))

	require.Equal(t, []string{"alice.eth"}, savedUsernames(t, s))
}

func TestUnconfirmedTransactionSavesNothing(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	synced := recordSyncs(s)

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Failed))
	s.handleWalletEvent(statusChanged(t, sendtype.ENSSetPubKey, "bob.eth", ac.Pending))
	s.handleWalletEvent(statusChanged(t, sendtype.Transfer, "carol", ac.Success))

	require.Empty(t, savedUsernames(t, s))
	require.Empty(t, *synced)
}

func TestConfirmedReleaseRemovesUsername(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	synced := recordSyncs(s)
	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success))

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRelease, "alice", ac.Success))

	require.Empty(t, savedUsernames(t, s))
	require.Len(t, *synced, 2)
	require.True(t, (*synced)[1].Removed)
}

func TestConfirmationBeforeMessengerIsSyncedOnInit(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success))
	require.Equal(t, []string{"alice.stateofus.eth"}, savedUsernames(t, s))

	synced := recordSyncs(s)
	require.Len(t, *synced, 1)
	require.Equal(t, "alice.stateofus.eth", (*synced)[0].Username)
}

func TestConfirmedReleaseOfPreferredNamePicksNextNameOnChain(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success))
	s.handleWalletEvent(statusChanged(t, sendtype.ENSSetPubKey, "bob.eth", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRelease, "alice", ac.Success))

	require.Equal(t, "bob.eth", preferredName(t, s))
}

func TestConfirmedReleaseOfLastPreferredNameClearsIt(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRelease, "alice", ac.Success))

	require.Empty(t, preferredName(t, s))
}

func TestConfirmedReleaseKeepsOtherPreferredName(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success))
	s.handleWalletEvent(statusChanged(t, sendtype.ENSSetPubKey, "bob.eth", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "bob.eth"))

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRelease, "alice", ac.Success))

	require.Equal(t, "bob.eth", preferredName(t, s))
}

func TestStartedServiceReceivesConfirmationSentRightAfterStart(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	feed := &event.Feed{}
	s.walletFeed = feed
	require.NoError(t, s.Start())
	defer func() { require.NoError(t, s.Stop()) }()

	require.Equal(t, 1, feed.Send(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success)))
	require.Eventually(t, func() bool {
		return len(savedUsernames(t, s)) == 1
	}, 5*time.Second, 10*time.Millisecond)
}

func TestConfirmedSetPubKeyToAnotherKeySavesNothing(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)

	s.handleWalletEvent(statusChangedWithKey(t, sendtype.ENSSetPubKey, "alice.eth", "0x02", ac.Success))
	s.handleWalletEvent(statusChangedWithKey(t, sendtype.ENSSetPubKey, "bob.eth", "0x01", ac.Success))

	require.Equal(t, []string{"bob.eth"}, savedUsernames(t, s))
}

func pendingTx(sendType sendtype.SendType, username, hash string) pendingtxtracker.StatusChangedPayload {
	return pendingtxtracker.StatusChangedPayload{
		TxIdentity: pendingtxtracker.TxIdentity{ChainID: walletCommon.ChainID(testChainID), Hash: eth.HexToHash(hash)},
		TxDetails: pendingtxtracker.TxDetails{
			SendDetails: &responses.SendDetails{SendType: int(sendType), Username: username, PublicKey: ownPublicKey},
		},
		Status: ac.Pending,
	}
}

func TestPendingUsernamesAreTheInFlightENSTransactions(t *testing.T) {
	toOtherKey := pendingTx(sendtype.ENSSetPubKey, "dave.eth", "0x06")
	toOtherKey.SendDetails.PublicKey = "0x02"
	registerForOtherKey := pendingTx(sendtype.ENSRegister, "erin", "0x07")
	registerForOtherKey.SendDetails.PublicKey = "0x02"
	pending := pendingUsernames([]pendingtxtracker.StatusChangedPayload{
		pendingTx(sendtype.ENSRegister, "alice", "0x01"),
		pendingTx(sendtype.ENSSetPubKey, "bob.eth", "0x02"),
		pendingTx(sendtype.ENSRelease, "carol", "0x03"),
		pendingTx(sendtype.Transfer, "", "0x04"),
		{TxIdentity: pendingtxtracker.TxIdentity{ChainID: walletCommon.ChainID(testChainID), Hash: eth.HexToHash("0x05")}},
		toOtherKey,
		registerForOtherKey,
	}, func(publicKey string) bool { return publicKey == "" || publicKey == "0x01" })

	require.Equal(t, []PendingUsername{
		{ChainID: testChainID, Username: "alice.stateofus.eth", TxHash: eth.HexToHash("0x01").Hex(), SendType: int(sendtype.ENSRegister)},
		{ChainID: testChainID, Username: "bob.eth", TxHash: eth.HexToHash("0x02").Hex(), SendType: int(sendtype.ENSSetPubKey)},
		{ChainID: testChainID, Username: "carol.stateofus.eth", TxHash: eth.HexToHash("0x03").Hex(), SendType: int(sendtype.ENSRelease)},
	}, pending)
}

func TestConfirmedReleaseOfPreferredNameStillSavedOnAnotherChainKeepsIt(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRegister, "alice", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSRegister, "alice", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSSetPubKey, "bob.eth", "", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))

	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSRelease, "alice", "", ac.Success))

	require.Equal(t, "alice.stateofus.eth", preferredName(t, s))
}

func TestConfirmedReleaseOfPreferredNameOnTheActiveChainMovesIt(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRegister, "alice", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSSetPubKey, "bob.eth", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSRegister, "alice", "", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))

	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRelease, "alice", "", ac.Success))

	require.Equal(t, "bob.eth", preferredName(t, s))
}

func TestConfirmedReleaseOnMainnetWhileOnTestnetKeepsTheTestnetCopy(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	require.NoError(t, s.settings.SaveSettingField(settings.TestNetworksEnabled, true))
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRegister, "alice", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSRegister, "alice", "", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))

	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRelease, "alice", "", ac.Success))

	require.Equal(t, "alice.stateofus.eth", preferredName(t, s))
}

func TestConfirmedReleaseOnAnotherChainPicksTheNextNameOnTheActiveChain(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSRegister, "alice", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSSetPubKey, "bob.eth", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSSetPubKey, "carol.eth", "", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))

	s.handleWalletEvent(statusChangedOn(t, 11155111, sendtype.ENSRelease, "alice", "", ac.Success))

	require.Equal(t, "carol.eth", preferredName(t, s))
}

func TestConfirmedReleaseKeepsThePreferredNameWhenTheTestnetSettingCannotBeRead(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRegister, "alice", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSSetPubKey, "bob.eth", "", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))
	_, err := s.api.db.db.Exec(`UPDATE settings SET test_networks_enabled = 'not-a-bool'`)
	require.NoError(t, err)
	_, err = s.settings.GetTestNetworksEnabled()
	require.Error(t, err)

	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRelease, "alice", "", ac.Success))

	require.Equal(t, "alice.stateofus.eth", preferredName(t, s))
}

func TestConfirmedReleaseOfPreferredNameGoesThroughTheSettingsChangePath(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRegister, "alice", "", ac.Success))
	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSSetPubKey, "bob.eth", "", ac.Success))
	require.NoError(t, s.settings.SaveSettingField(settings.PreferredName, "alice.stateofus.eth"))
	changes := s.settings.SubscribeToChanges()
	for len(s.settings.SyncQueue) > 0 {
		<-s.settings.SyncQueue
	}

	s.handleWalletEvent(statusChangedOn(t, 1, sendtype.ENSRelease, "alice", "", ac.Success))

	change := <-changes
	require.Equal(t, settings.PreferredName.GetReactName(), change.GetReactName(), "the messenger updates the self contact from this")
	require.Equal(t, "bob.eth", change.Value)
	synced := <-s.settings.SyncQueue
	require.Equal(t, settings.PreferredName.GetReactName(), synced.GetReactName(), "paired devices get the change from this")
	require.Equal(t, "bob.eth", synced.Value)
}

func TestConfirmedRegistrationWithoutPublicKeySavesNothing(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)

	s.handleWalletEvent(statusChangedFor(t, testChainID, sendtype.ENSRegister, "alice", "", ac.Success))

	require.Empty(t, savedUsernames(t, s))
}

func TestConfirmedRegistrationSavesNothingWhenTheOwnKeyCannotBeRead(t *testing.T) {
	s, cleanup := setupTestService(t)
	defer cleanup()
	recordSyncs(s)
	_, err := s.api.db.db.Exec(`ALTER TABLE settings RENAME COLUMN public_key TO public_key_unreadable`)
	require.NoError(t, err)

	s.handleWalletEvent(statusChanged(t, sendtype.ENSRegister, "alice", ac.Success))

	require.Empty(t, savedUsernames(t, s))
}
