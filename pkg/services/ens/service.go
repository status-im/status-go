package ens

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/event"
	ethRpc "github.com/ethereum/go-ethereum/rpc"

	accsmanagement "github.com/status-im/status-go/internal/accounts-management"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/params"
	ac "github.com/status-im/status-go/pkg/services/wallet/activity/common"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker"
	"github.com/status-im/status-go/pkg/services/wallet/router/sendtype"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

const statusDomain = ".stateofus.eth"

// NewService initializes service instance.
func NewService(rpcClient *rpc.Client, accountsManager *accsmanagement.AccountsManager, pendingTracker *pendingtxtracker.PendingTxTracker,
	config *params.NodeConfig, appDb *sql.DB, timeSource func() time.Time, walletFeed *event.Feed) *Service {
	service := &Service{
		rpcClient:       rpcClient,
		accountsManager: accountsManager,
		pendingTracker:  pendingTracker,
		config:          config,
		walletFeed:      walletFeed,
		logger:          logutils.ZapLogger().Named("ens"),
	}
	if appDb != nil {
		settingsDB, err := settings.MakeNewDB(appDb)
		if err != nil {
			service.logger.Error("failed to open settings", zap.Error(err))
		}
		service.settings = settingsDB
	}
	service.api = NewAPI(rpcClient, accountsManager, pendingTracker, config, appDb, timeSource, &service.syncUserDetailFunc)
	service.api.isOwnPublicKey = service.isOwnPublicKey
	return service
}

// Service is a browsers service.
type Service struct {
	rpcClient          *rpc.Client
	accountsManager    *accsmanagement.AccountsManager
	pendingTracker     *pendingtxtracker.PendingTxTracker
	config             *params.NodeConfig
	api                *API
	syncUserDetailFunc syncUsernameDetail
	walletFeed         *event.Feed
	walletWatcher      *walletevent.Watcher
	settings           *settings.Database
	logger             *zap.Logger

	syncMu   sync.Mutex
	unsynced []*UsernameDetail
}

func (s *Service) Init(syncUserDetailFunc syncUsernameDetail) {
	s.syncMu.Lock()
	s.syncUserDetailFunc = syncUserDetailFunc
	unsynced := s.unsynced
	s.unsynced = nil
	s.syncMu.Unlock()

	for _, ud := range unsynced {
		s.syncUsername(ud)
	}
}

// Start a service.
func (s *Service) Start() error {
	if s.walletFeed != nil {
		s.walletWatcher = walletevent.NewWatcher(s.walletFeed, s.handleWalletEvent)
		s.walletWatcher.Start()
	}
	return nil
}

// Stop a service.
func (s *Service) Stop() error {
	if s.walletWatcher != nil {
		s.walletWatcher.Stop()
		s.walletWatcher = nil
	}
	s.api.Stop()
	return nil
}

func (s *Service) API() *API {
	return s.api
}

// APIs returns list of available RPC APIs.
func (s *Service) APIs() []ethRpc.API {
	return []ethRpc.API{
		{
			Namespace: "ens",
			Version:   "0.1.0",
			Service:   s.api,
		},
	}
}

// handleWalletEvent saves the user's ENS username once the transaction that
// claims it succeeds, and drops it once the release succeeds.
func (s *Service) handleWalletEvent(event walletevent.Event) {
	if event.Type != pendingtxtracker.EventPendingTransactionStatusChanged {
		return
	}
	var p pendingtxtracker.StatusChangedPayload
	if err := json.Unmarshal([]byte(event.Message), &p); err != nil {
		s.logger.Error("failed to parse transaction status", zap.Error(err))
		return
	}
	if p.Status != ac.Success || p.SendDetails == nil || p.SendDetails.Username == "" {
		return
	}

	chainID := uint64(p.ChainID)
	username := withStatusDomain(p.SendDetails.Username)
	var ud *UsernameDetail
	var err error
	switch sendtype.SendType(p.SendDetails.SendType) {
	case sendtype.ENSRegister, sendtype.ENSSetPubKey:
		if !s.isOwnPublicKey(p.SendDetails.PublicKey) {
			return
		}
		ud, err = s.api.saveUsername(chainID, username)
	case sendtype.ENSRelease:
		ud, err = s.api.removeUsername(chainID, username)
	default:
		return
	}
	if err != nil {
		s.logger.Error("failed to update ENS username", zap.String("username", username), zap.Error(err))
		return
	}
	if ud == nil {
		return
	}
	s.syncUsername(ud)
	if ud.Removed {
		s.replacePreferredName(chainID, username)
	}
}

// isOwnPublicKey reports whether a tx set publicKey to the user's chat key. When
// that can't be told, it reports false: a username is saved only when it is.
func (s *Service) isOwnPublicKey(publicKey string) bool {
	if publicKey == "" || s.settings == nil {
		return false
	}
	own, err := s.settings.GetPublicKey()
	if err != nil {
		s.logger.Error("failed to read own public key", zap.Error(err))
		return false
	}
	return strings.EqualFold(own, publicKey)
}

// replacePreferredName moves the preferred name off a released username. A
// copy still saved on the active chain, mainnet or testnet, stays preferred;
// otherwise the next username on the active chain is used, else the next on
// the released name's chain, if any.
func (s *Service) replacePreferredName(chainID uint64, released string) {
	if s.settings == nil {
		return
	}
	preferred, err := s.settings.ENSName()
	if err != nil {
		s.logger.Error("failed to read preferred name", zap.Error(err))
		return
	}
	if preferred != released {
		return
	}
	saved, err := s.api.GetEnsUsernames(context.Background())
	if err != nil {
		s.logger.Error("failed to read ENS usernames", zap.Error(err))
		return
	}
	activeChainID := walletCommon.EthereumMainnet
	testnet, err := s.settings.GetTestNetworksEnabled()
	if err != nil {
		s.logger.Error("failed to read test networks setting", zap.Error(err))
		return
	}
	if testnet {
		activeChainID = walletCommon.EthereumSepolia
	}
	nextOnActive, nextOnTxChain := "", ""
	for _, ud := range saved {
		if ud.Username == released && ud.ChainID == activeChainID {
			return
		}
		if nextOnActive == "" && ud.ChainID == activeChainID {
			nextOnActive = ud.Username
		}
		if nextOnTxChain == "" && ud.ChainID == chainID {
			nextOnTxChain = ud.Username
		}
	}
	next := nextOnActive
	if next == "" {
		next = nextOnTxChain
	}
	if err := s.settings.SaveSettingField(settings.PreferredName, next); err != nil {
		s.logger.Error("failed to save preferred name", zap.Error(err))
	}
}

// syncUsername holds the change until the messenger is ready to sync it.
func (s *Service) syncUsername(ud *UsernameDetail) {
	s.syncMu.Lock()
	syncFunc := s.syncUserDetailFunc
	if syncFunc == nil {
		s.unsynced = append(s.unsynced, ud)
	}
	s.syncMu.Unlock()

	if syncFunc == nil {
		return
	}
	if err := syncFunc(context.Background(), ud); err != nil {
		s.logger.Error("failed to sync ENS username", zap.String("username", ud.Username), zap.Error(err))
	}
}

func withStatusDomain(username string) string {
	if strings.HasSuffix(username, ".eth") {
		return username
	}
	return username + statusDomain
}
