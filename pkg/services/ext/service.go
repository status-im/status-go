package ext

import (
	"crypto/ecdsa"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.uber.org/zap"

	commongethtypes "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/node"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/libp2p/go-libp2p/core/peer"

	accsmanagement "github.com/status-im/status-go/internal/accounts-management"
	"github.com/status-im/status-go/internal/connection"
	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	"github.com/status-im/status-go/internal/images"
	"github.com/status-im/status-go/internal/instrumentation/trace"
	"github.com/status-im/status-go/internal/pausable"
	"github.com/status-im/status-go/internal/protocol"
	"github.com/status-im/status-go/internal/protocol/communities"
	communitiestoken "github.com/status-im/status-go/internal/protocol/communities/token"
	"github.com/status-im/status-go/internal/protocol/ens"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/pushnotificationclient"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/internal/timesource"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/messaging"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/multiformat"
	"github.com/status-im/status-go/pkg/pubsub"
	"github.com/status-im/status-go/pkg/services/browsers"
	"github.com/status-im/status-go/pkg/services/communitytokens"
	mailserversDB "github.com/status-im/status-go/pkg/services/mailservers"
	"github.com/status-im/status-go/pkg/services/media"
	"github.com/status-im/status-go/pkg/services/personal"
	"github.com/status-im/status-go/pkg/services/wallet"
	"github.com/status-im/status-go/pkg/services/wallet/collectibles"
	w_common "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
)

const infinityString = "∞"
const providerID = "community"

func isPinnedBootstrapDisabledByEnv() bool {
	switch os.Getenv("STATUS_GO_DISABLE_PINNED_BOOTSTRAP") {
	case "1", "true", "TRUE", "True", "yes", "YES", "Yes":
		return true
	default:
		return false
	}
}

// EnvelopeEventsHandler used for two different event types.
type EnvelopeEventsHandler interface {
	EnvelopeSent([][]byte)
	EnvelopeExpired([][]byte, error)
	MailServerRequestCompleted(types.Hash, types.Hash, []byte, error)
	MailServerRequestExpired(types.Hash)
}

// Service is a service that provides some additional API to whisper-based protocols like Whisper or Waku.
type Service struct {
	pausable.PauseBroadcaster
	// messagingBackend is the backend of messaging.
	messagingBackend messaging.Backend
	// messaging and messenger are written under startMu and messengerMu (InitProtocol,
	// Stop). Holders of startMu read them directly. Everything else reads them through
	// currentMessaging() and currentMessenger(), since Stop clears them while that work
	// may still run, e.g. on logout. The PublicAPI methods that call the messenger still
	// read the field directly: they run as RPC calls of the logged-in session.
	messaging       messagingLayer
	messenger       *protocol.Messenger
	messengerMu     sync.RWMutex
	cancelMessenger chan struct{}
	rpcClient       *rpc.Client
	config          params.NodeConfig
	accountsDB      *accounts.Database
	multiAccountsDB *multiaccounts.Database
	account         *multiaccounts.Account

	// startMu serializes StartMessenger, Stop and InitProtocol, and guards the flags and
	// cancelMessenger. messagingStarted keeps a retried start from starting the messaging
	// layer twice.
	startMu          sync.Mutex
	messengerStarted bool
	messagingStarted bool
	// messengerSeam replaces the messenger startMessenger starts, in tests.
	messengerSeam startableMessenger
	// messengerShutdownSeam replaces the messenger's Shutdown in teardownLocked, in tests.
	messengerShutdownSeam func(*protocol.Messenger) error

	connectionStateMu      sync.Mutex
	lastConnectionState    connection.State
	hasLastConnectionState bool

	logger *zap.Logger
}

// messagingLayer is the part of the messaging API the service drives.
type messagingLayer interface {
	Start() error
	Stop() error
	Metrics() string
	ConnectionStatus() messagingtypes.ConnectionStatus
	TrafficReport() messagingtypes.TrafficReport
	ResetTrafficStats()
	PeerID() peer.ID
}

// Make sure that Service implements node.Service interface.
var _ node.Lifecycle = (*Service)(nil)

func New(
	config params.NodeConfig,
	rpcClient *rpc.Client,
	logger *zap.Logger,
) *Service {
	return &Service{
		rpcClient: rpcClient,
		config:    config,
		logger:    logger,
	}
}

type InitProtocolParams struct {
	Identity               *ecdsa.PrivateKey
	AppDB                  *sql.DB
	WalletDB               *sql.DB
	HTTPServer             *media.Server
	MultiAccountDB         *multiaccounts.Database
	Account                *multiaccounts.Account
	AccountsManager        *accsmanagement.AccountsManager
	RPCClient              *rpc.Client
	WalletService          *wallet.Service
	CommunityTokensService *communitytokens.Service
	AccountsPublisher      *pubsub.Publisher
	TimeSource             timesource.Provider
	MetricsEnabled         bool
	TokenManager           communities.TokenManager
	TokenBalanceManager    communities.TokenBalanceManager
	NetworkManager         communities.NetworkManager
}

// MessagingBackend returns the messaging backend of this login.
func (s *Service) MessagingBackend() messaging.Backend {
	return s.messagingBackend
}

func (s *Service) InitProtocol(params InitProtocolParams) error {
	var err error
	if !s.config.ShhextConfig.PFSEnabled {
		return nil
	}

	// Held until both replacements are published, so a start can't run the stopped
	// messenger and messaging layer, or the new messaging layer with the old messenger.
	s.startMu.Lock()
	defer s.startMu.Unlock()

	// If Messenger has been already set up, we need to shut it down
	// before we init it again. Otherwise, it will lead to goroutines leakage
	// due to not stopped filters.
	if err := s.teardownLocked(); err != nil {
		return err
	}

	// This directory should have already been created in loadNodeConfig, keeping this to ensure.
	dataDir := filepath.Clean(s.config.RootDataDir)

	if err := os.MkdirAll(dataDir, os.ModePerm); err != nil {
		return err
	}

	s.accountsDB, err = accounts.NewDB(params.AppDB)
	if err != nil {
		return err
	}
	s.multiAccountsDB = params.MultiAccountDB
	s.account = params.Account

	err = sqlite.Migrate(params.AppDB)
	if err != nil {
		return err
	}

	nodeKey, err := obtainNodeKey(&s.config)
	if err != nil {
		return err
	}

	envelopeEventsConfig := &messagingtypes.EnvelopeEventsConfig{
		MaxMessageDeliveryAttempts: s.config.ShhextConfig.MaxMessageDeliveryAttempts,
		MailServerConfirmations:    s.config.ShhextConfig.MailServerConfirmations,
		EnvelopeEventsHandler:      EnvelopeSignalHandler{session: signal.CurrentSession()},
	}

	tracer := trace.NewNoopTracer()
	if s.config.OTELConfig.Enabled {
		name := params.Account.Name
		if name == "" {
			name = crypto.PubkeyToHex(&params.Identity.PublicKey)[0:8]
		}
		tracer = trace.NewTracer(otel.Tracer(name))
	}

	backend, err := messaging.ParseBackend(s.config.WakuV2Config.Backend)
	if err != nil {
		return err
	}

	core, err := messaging.NewCore(
		messaging.CoreParams{
			Identity:       params.Identity,
			NodeKey:        nodeKey,
			WakuConfig:     s.config.WakuV2Config,
			Fleet:          s.config.ClusterConfig.Fleet,
			Mode:           messaging.ModeFromLightClient(s.config.WakuV2Config.LightClient),
			Backend:        backend,
			InstallationID: s.config.ShhextConfig.InstallationID,
			TimeSource:     params.TimeSource,
			DataDir:        filepath.Join(dataDir, "logos-delivery", params.Account.KeyUID),
		},
		messaging.WithSQLitePersistence(params.AppDB),
		messaging.WithLogger(s.logger),
		messaging.WithEnvelopeEventsConfig(envelopeEventsConfig),
		messaging.WithMetrics(params.MetricsEnabled),
		messaging.WithTracer(tracer),
	)
	if err != nil {
		return err
	}
	messagingAPI := core.API()

	messenger, err := s.newMessenger(params, messagingAPI, envelopeEventsConfig, tracer)
	if err != nil {
		if stopErr := messagingAPI.Stop(); stopErr != nil {
			s.logger.Warn("failed to stop the messaging layer of a failed init", zap.Error(stopErr))
		}
		return err
	}

	s.messengerMu.Lock()
	s.messaging = messagingAPI
	s.messagingBackend = backend.Resolve()
	s.messenger = messenger
	s.messengerMu.Unlock()
	return nil
}

// newMessenger builds the messenger on the messaging layer and initializes its
// installations. On a failure the messenger never started, so there is nothing of it to
// shut down: the caller stops the messaging layer. The community readers its
// communities manager set on the shared media server are put back as they were.
func (s *Service) newMessenger(params InitProtocolParams, messagingAPI *messaging.API, envelopeEventsConfig *messagingtypes.EnvelopeEventsConfig, tracer trace.Tracer) (_ *protocol.Messenger, err error) {
	if params.HTTPServer != nil {
		readers := params.HTTPServer.CommunityReaders()
		defer func() {
			if err != nil {
				params.HTTPServer.SetCommunityReaders(readers)
			}
		}()
	}

	ensVerifier := ens.New(
		s.logger,
		params.TimeSource,
		params.AppDB,
		s.config.ShhextConfig.VerifyENSURL,
		s.config.ShhextConfig.VerifyENSContractAddress,
	)

	options, err := buildMessengerOptions(s.config, params.Identity, params.AppDB, params.WalletDB, params.HTTPServer,
		s.rpcClient, s.multiAccountsDB, params.Account, envelopeEventsConfig, s.accountsDB, params.WalletService,
		params.CommunityTokensService, s.logger, &MessengerSignalsHandler{session: signal.CurrentSession()}, params.AccountsManager, params.AccountsPublisher,
		ensVerifier, params.TokenManager, params.TokenBalanceManager, params.NetworkManager)
	if err != nil {
		return nil, err
	}
	options = append(options, protocol.WithTracer(tracer))

	messenger, err := protocol.NewMessenger(
		params.Identity,
		messagingAPI,
		s.config.ShhextConfig.InstallationID,
		options...,
	)
	if err != nil {
		return nil, err
	}

	// Be mindful of adding more initialization code, as it can easily
	// impact login times for mobile users. For example, we avoid calling
	// messenger.InitFilters here.
	if err := messenger.InitInstallations(); err != nil {
		return nil, err
	}
	return messenger, nil
}

// StartMessenger starts the messenger of the logged-in session. Once it is started,
// later calls return an empty response: every client attach to a logged-in session
// calls it, and so does the boot login. A failed start can be retried: the messenger
// starts nothing until its fallible steps pass, and the messaging layer starts once.
func (s *Service) StartMessenger() (*protocol.MessengerResponse, error) {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.messengerStarted {
		return &protocol.MessengerResponse{}, nil
	}
	response, err := s.startMessenger()
	if err != nil {
		return nil, err
	}
	s.messengerStarted = true
	return response, nil
}

// startableMessenger is the part of the messenger that startMessenger drives.
type startableMessenger interface {
	Start() (*protocol.MessengerResponse, error)
	ConnectionChanged(connection.State)
	StartRetrieveMessagesLoop(time.Duration, <-chan struct{})
}

func (s *Service) startMessenger() (*protocol.MessengerResponse, error) {
	if s.messaging == nil {
		return nil, errors.New("messaging is not initialized")
	}
	if !s.messagingStarted {
		if err := s.messaging.Start(); err != nil {
			return nil, err
		}
		s.messagingStarted = true
	}

	messenger := s.messengerSeam
	if messenger == nil {
		m, err := s.messengerOrErr()
		if err != nil {
			return nil, err
		}
		messenger = m
	}

	// Start a loop that retrieves all messages and propagates them to status-mobile.
	s.cancelMessenger = make(chan struct{})
	response, err := messenger.Start()
	if err != nil {
		return nil, err
	}

	// Android can report connectivity before login; apply the latest known state
	// now that messenger exists so expensive/offline gates are correct from start.
	s.connectionStateMu.Lock()
	hasLastState := s.hasLastConnectionState
	lastState := s.lastConnectionState
	s.connectionStateMu.Unlock()
	if hasLastState {
		messenger.ConnectionChanged(lastState)
	}

	s.MarkStarted()
	messenger.StartRetrieveMessagesLoop(time.Second, s.cancelMessenger)

	return response, nil
}

func (s *Service) EnableInstallation(installationID string) error {
	messenger, err := s.messengerOrErr()
	if err != nil {
		return err
	}
	_, err = messenger.EnableInstallation(installationID)
	return err
}

// DisableInstallation disables an installation for multi-device sync.
func (s *Service) DisableInstallation(installationID string) error {
	messenger, err := s.messengerOrErr()
	if err != nil {
		return err
	}
	return messenger.DisableInstallation(installationID)
}

// APIs returns a list of new APIs.
func (s *Service) APIs() []gethrpc.API {
	panic("this is abstract service, use shhext or wakuext implementation")
}

// Start is run when a service is started.
func (s *Service) Start() error {
	return nil
}

// Stop is run when a service is stopped.
func (s *Service) Stop() error {
	s.logger.Info("Stopping shhext service")
	// Held for the whole teardown, so a client attach during logout can't start the
	// messaging layer being stopped.
	s.startMu.Lock()
	defer s.startMu.Unlock()

	// The teardown drops the messenger and the messaging layer even when it fails.
	err := s.teardownLocked()
	s.MarkStopped()
	return err
}

// teardownLocked shuts the messenger and the messaging layer down and drops them, so a
// start finds nothing to start until InitProtocol publishes replacements. A messenger
// whose Shutdown fails is dropped too: Shutdown stopped it before its shutdown tasks ran.
// A messaging layer that fails to stop is dropped too: its stop can't be retried. The caller holds startMu.
func (s *Service) teardownLocked() error {
	if s.cancelMessenger != nil {
		select {
		case <-s.cancelMessenger:
			// channel already closed
		default:
			close(s.cancelMessenger)
			s.cancelMessenger = nil
		}
	}

	var shutdownErr error
	if messenger := s.currentMessenger(); messenger != nil {
		shutdown := messenger.Shutdown
		if s.messengerShutdownSeam != nil {
			shutdown = func() error { return s.messengerShutdownSeam(messenger) }
		}
		if shutdownErr = shutdown(); shutdownErr != nil {
			s.logger.Error("failed to stop messenger", zap.Error(shutdownErr))
		}
		s.setMessenger(nil)
	}
	s.messengerStarted = false

	var stopErr error
	if s.messaging != nil {
		if stopErr = s.messaging.Stop(); stopErr != nil {
			s.logger.Error("failed to stop messaging", zap.Error(stopErr))
		}
		s.messengerMu.Lock()
		s.messaging = nil
		s.messengerMu.Unlock()
	}
	s.messagingStarted = false
	return errors.Join(shutdownErr, stopErr)
}

func buildMessengerOptions(
	config params.NodeConfig,
	identity *ecdsa.PrivateKey,
	appDb *sql.DB,
	walletDb *sql.DB,
	httpServer *media.Server,
	rpcClient *rpc.Client,
	multiAccounts *multiaccounts.Database,
	account *multiaccounts.Account,
	envelopeEventsConfig *messagingtypes.EnvelopeEventsConfig,
	accountsDB *accounts.Database,
	walletService *wallet.Service,
	communityTokensService *communitytokens.Service,
	logger *zap.Logger,
	messengerSignalsHandler protocol.MessengerSignalsHandler,
	accountsManager *accsmanagement.AccountsManager,
	accountsPublisher *pubsub.Publisher,
	ensVerifier *ens.Verifier,
	tokenManager communities.TokenManager,
	tokenBalanceManager communities.TokenBalanceManager,
	networkManager communities.NetworkManager,
) ([]protocol.Option, error) {
	personalService := personal.New()
	enablePinnedBootstrap := !isPinnedBootstrapDisabledByEnv()
	options := []protocol.Option{
		protocol.WithCustomLogger(logger),
		protocol.WithEnablePinnedBootstrap(enablePinnedBootstrap),
		protocol.WithPushNotifications(),
		protocol.WithDatabase(appDb),
		protocol.WithWalletDatabase(walletDb),
		protocol.WithMultiAccounts(multiAccounts),
		protocol.WithMailserversDatabase(mailserversDB.NewDB(appDb)),
		protocol.WithAccount(account),
		protocol.WithBrowserDatabase(browsers.NewDB(appDb)),
		protocol.WithEnvelopeEventsConfig(envelopeEventsConfig),
		protocol.WithSignalsHandler(messengerSignalsHandler),
		protocol.WithENSVerifier(ensVerifier),
		protocol.WithClusterConfig(config.ClusterConfig),
		protocol.WithTorrentConfig(&config.TorrentConfig),
		protocol.WithLogosStorageConfig(&config.LogosStorageConfig),
		protocol.WithImportInitialDelay(config.ImportInitialDelay),
		protocol.WithMessageArchiveInterval(config.MessageArchiveInterval),
		protocol.WithHTTPServer(httpServer),
		protocol.WithRPCClient(rpcClient),
		protocol.WithMessageCSV(config.OutputMessageCSVEnabled),
		protocol.WithWalletService(walletService),
		protocol.WithCommunityTokensService(communityTokensService),
		protocol.WithAccountsManager(accountsManager),
		protocol.WithAccountsPublisher(accountsPublisher),
		protocol.WithMessageSigner(personalService),
		protocol.WithTokenManager(tokenManager),
		protocol.WithTokenBalanceManager(tokenBalanceManager),
		protocol.WithNetworkManager(networkManager),
	}

	if config.ShhextConfig.DataSyncEnabled {
		options = append(options, protocol.WithDatasync())
	}

	options = append(options, protocol.WithThreads())

	if config.ShhextConfig.AllowForceCommunityMembersReevaluation {
		options = append(options, protocol.WithCommunityManagerOptions([]communities.ManagerOption{
			communities.WithAllowForcingCommunityMembersReevaluation(true),
		}))
	}

	settings, err := accountsDB.GetSettings()
	if err != sql.ErrNoRows && err != nil {
		return nil, err
	}

	options = append(options, protocol.WithPushNotificationClientConfig(&pushnotificationclient.Config{
		DefaultServers:             config.ShhextConfig.PushNotificationsServers,
		BlockMentions:              settings.PushNotificationsBlockMentions,
		SendEnabled:                settings.SendPushNotifications,
		AllowFromContactsOnly:      settings.PushNotificationsFromContactsOnly,
		RemoteNotificationsEnabled: settings.RemotePushNotificationsEnabled,
	}))

	return options, nil
}

func (s *Service) Messenger() *protocol.Messenger {
	return s.currentMessenger()
}

func (s *Service) Metrics() string {
	messaging := s.currentMessaging()
	if messaging == nil {
		return ""
	}
	return messaging.Metrics()
}

func tokenURIToCommunityID(tokenURI string) string {
	tmpStr := strings.Split(tokenURI, "/")

	// Community NFTs have a tokenURI of the form "compressedCommunityID/tokenID"
	if len(tmpStr) != 2 {
		return ""
	}
	compressedCommunityID := tmpStr[0]

	hexCommunityID, err := multiformat.DeserializeCompressedKey(compressedCommunityID)
	if err != nil {
		return ""
	}

	pubKey, err := crypto.HexToPubkey(hexCommunityID)
	if err != nil {
		return ""
	}

	communityID := types.EncodeHex(crypto.CompressPubkey(pubKey))

	return communityID
}

func (s *Service) currentMessenger() *protocol.Messenger {
	s.messengerMu.RLock()
	defer s.messengerMu.RUnlock()
	return s.messenger
}

func (s *Service) currentMessaging() messagingLayer {
	s.messengerMu.RLock()
	defer s.messengerMu.RUnlock()
	return s.messaging
}

func (s *Service) setMessenger(messenger *protocol.Messenger) {
	s.messengerMu.Lock()
	defer s.messengerMu.Unlock()
	s.messenger = messenger
}

// communityInfoSource is what the wallet's community and collectible info needs from
// the messenger. That work runs on its own goroutines: it takes the messenger once and
// keeps using it, so a concurrent Stop (logout) makes its calls fail instead of leaving
// it with a nil messenger halfway.
type communityInfoSource interface {
	FindCommunityInfoFromDB(communityID string) (*communities.Community, error)
	FetchCommunity(request *protocol.FetchCommunityRequest) (*communities.Community, error)
	GetCommunityToken(communityID string, chainID int, address string) (*communitiestoken.CommunityToken, error)
}

func (s *Service) communityInfoSource() (communityInfoSource, error) {
	return s.messengerOrErr()
}

// messengerOrErr returns the messenger, or an error when there is none (before Init or
// after Stop).
func (s *Service) messengerOrErr() (*protocol.Messenger, error) {
	messenger := s.currentMessenger()
	if messenger == nil {
		return nil, fmt.Errorf("messenger not ready")
	}
	return messenger, nil
}

func (s *Service) GetCommunityID(tokenURI string) string {
	if tokenURI != "" {
		return tokenURIToCommunityID(tokenURI)
	}
	return ""
}

func (s *Service) FillCollectiblesMetadata(communityID string, cs []*thirdparty.FullCollectibleData) (bool, error) {
	source, err := s.communityInfoSource()
	if err != nil {
		return false, err
	}

	community, err := fetchCommunityInfoForCollectibles(source, communityID, collectibles.IDsFromAssets(cs))
	if err != nil {
		return false, err
	}
	if community == nil {
		return false, nil
	}

	for _, collectible := range cs {
		err := fillCollectibleMetadataFrom(source, community, collectible)
		if err != nil {
			return true, err
		}
	}

	return true, nil
}

func (s *Service) FillCollectibleMetadata(community *communities.Community, collectible *thirdparty.FullCollectibleData) error {
	source, err := s.communityInfoSource()
	if err != nil {
		return err
	}
	return fillCollectibleMetadataFrom(source, community, collectible)
}

func fillCollectibleMetadataFrom(source communityInfoSource, community *communities.Community, collectible *thirdparty.FullCollectibleData) error {
	if collectible == nil {
		return fmt.Errorf("empty collectible")
	}

	id := collectible.CollectibleData.ID
	communityID := collectible.CollectibleData.CommunityID

	if communityID == "" {
		return fmt.Errorf("invalid communityID")
	}

	tokenMetadata, err := fetchCommunityCollectibleMetadata(community, id.ContractID)

	if err != nil {
		return err
	}

	if tokenMetadata == nil {
		return nil
	}

	communityToken, err := source.GetCommunityToken(communityID, int(id.ContractID.ChainID), id.ContractID.Address.String())
	if err != nil {
		return err
	}

	permission := fetchCommunityCollectiblePermission(community, id)

	fillCollectibleMetadata(collectible, community, tokenMetadata, communityToken, permission)

	return nil
}

// fillCollectibleMetadata enriches collectible from the community description
// token metadata. communityToken may be nil: the community_tokens table is
// populated by a separate sync path and can lag behind the community
// description (e.g. right after a profile sync on a fresh device).
func fillCollectibleMetadata(
	collectible *thirdparty.FullCollectibleData,
	community *communities.Community,
	tokenMetadata *protobuf.CommunityTokenMetadata,
	communityToken *communitiestoken.CommunityToken,
	permission *communities.CommunityTokenPermission,
) {
	id := collectible.CollectibleData.ID
	communityID := collectible.CollectibleData.CommunityID

	privilegesLevel := communitiestoken.CommunityLevel
	if permission != nil {
		privilegesLevel = permissionTypeToPrivilegesLevel(permission.GetType())
	}

	imagePayload, _ := images.GetPayloadFromURI(tokenMetadata.GetImage())

	collectible.CollectibleData.ContractType = w_common.ContractTypeERC721
	collectible.CollectibleData.Provider = providerID
	collectible.CollectibleData.Name = tokenMetadata.GetName()
	collectible.CollectibleData.Description = tokenMetadata.GetDescription()
	collectible.CollectibleData.ImagePayload = imagePayload
	collectible.CollectibleData.Traits = getCollectibleCommunityTraits(communityToken)
	if communityToken != nil {
		collectible.CollectibleData.Soulbound = !communityToken.Transferable
	}

	if collectible.CollectionData == nil {
		collectible.CollectionData = &thirdparty.CollectionData{
			ID:          id.ContractID,
			CommunityID: communityID,
		}
	}
	collectible.CollectionData.ContractType = w_common.ContractTypeERC721
	collectible.CollectionData.Provider = providerID
	collectible.CollectionData.Name = tokenMetadata.GetName()
	collectible.CollectionData.ImagePayload = imagePayload

	collectible.CommunityInfo = communityToInfo(community)

	collectible.CollectibleCommunityInfo = &thirdparty.CollectibleCommunityInfo{
		PrivilegesLevel: privilegesLevel,
	}
}

func permissionTypeToPrivilegesLevel(permissionType protobuf.CommunityTokenPermission_Type) communitiestoken.PrivilegesLevel {
	switch permissionType {
	case protobuf.CommunityTokenPermission_BECOME_TOKEN_OWNER:
		return communitiestoken.OwnerLevel
	case protobuf.CommunityTokenPermission_BECOME_TOKEN_MASTER:
		return communitiestoken.MasterLevel
	default:
		return communitiestoken.CommunityLevel
	}
}

func communityToInfo(community *communities.Community) *thirdparty.CommunityInfo {
	if community == nil {
		return nil
	}

	return &thirdparty.CommunityInfo{
		CommunityName:         community.Name(),
		CommunityColor:        community.Color(),
		CommunityImagePayload: fetchCommunityImage(community),
	}
}

func fetchCommunityFromStoreNodes(source communityInfoSource, communityID string) (*communities.Community, error) {
	community, err := source.FetchCommunity(&protocol.FetchCommunityRequest{
		CommunityKey:    communityID,
		TryDatabase:     false,
		WaitForResponse: true,
	})
	if err != nil {
		return nil, err
	}
	return community, nil
}

// Fetch latest community from store nodes.
func (s *Service) FetchCommunityInfo(communityID string) (*thirdparty.CommunityInfo, error) {
	source, err := s.communityInfoSource()
	if err != nil {
		return nil, err
	}
	return fetchCommunityInfo(source, communityID)
}

func fetchCommunityInfo(source communityInfoSource, communityID string) (*thirdparty.CommunityInfo, error) {
	community, err := source.FindCommunityInfoFromDB(communityID)
	if err != nil && err != communities.ErrOrgNotFound {
		return nil, err
	}

	// Fetch latest version from store nodes
	if community == nil || !community.IsControlNode() {
		community, err = fetchCommunityFromStoreNodes(source, communityID)
		if err != nil {
			return nil, err
		}
	}

	return communityToInfo(community), nil
}

// Fetch latest community from store nodes only if any collectibles data is missing.
func fetchCommunityInfoForCollectibles(source communityInfoSource, communityID string, ids []thirdparty.CollectibleUniqueID) (*communities.Community, error) {
	community, err := source.FindCommunityInfoFromDB(communityID)
	if err != nil && err != communities.ErrOrgNotFound {
		return nil, err
	}

	if community == nil {
		return fetchCommunityFromStoreNodes(source, communityID)
	}

	if community.IsControlNode() {
		return community, nil
	}

	contractIDs := func() map[string]thirdparty.ContractID {
		result := map[string]thirdparty.ContractID{}
		for _, id := range ids {
			result[id.HashKey()] = id.ContractID
		}
		return result
	}()

	hasAllMetadata := true
	for _, contractID := range contractIDs {
		tokenMetadata, err := fetchCommunityCollectibleMetadata(community, contractID)
		if err != nil {
			return nil, err
		}
		if tokenMetadata == nil {
			hasAllMetadata = false
			break
		}
	}

	if !hasAllMetadata {
		return fetchCommunityFromStoreNodes(source, communityID)
	}

	return community, nil
}

func fetchCommunityCollectibleMetadata(community *communities.Community, contractID thirdparty.ContractID) (*protobuf.CommunityTokenMetadata, error) {
	tokensMetadata := community.CommunityTokensMetadata()

	for _, tokenMetadata := range tokensMetadata {
		contractAddresses := tokenMetadata.GetContractAddresses()
		if contractAddresses[uint64(contractID.ChainID)] == contractID.Address.Hex() {
			return tokenMetadata, nil
		}
	}

	return nil, nil
}

func tokenCriterionContainsCollectible(tokenCriterion *protobuf.TokenCriteria, id thirdparty.CollectibleUniqueID) bool {
	// Check if token type matches
	if tokenCriterion.Type != protobuf.CommunityTokenType_ERC721 {
		return false
	}

	for chainID, contractAddressStr := range tokenCriterion.ContractAddresses {
		if chainID != uint64(id.ContractID.ChainID) {
			continue
		}

		contractAddress := commongethtypes.HexToAddress(contractAddressStr)
		if contractAddress != id.ContractID.Address {
			continue
		}

		if len(tokenCriterion.TokenIds) == 0 {
			return true
		}

		for _, tokenID := range tokenCriterion.TokenIds {
			tokenIDBigInt := new(big.Int).SetUint64(tokenID)
			if id.TokenID.Cmp(tokenIDBigInt) == 0 {
				return true
			}
		}
	}

	return false
}

func permissionContainsCollectible(permission *communities.CommunityTokenPermission, id thirdparty.CollectibleUniqueID) bool {
	// See if any token criterion contains the collectible we're looking for
	for _, tokenCriterion := range permission.TokenCriteria {
		if tokenCriterionContainsCollectible(tokenCriterion, id) {
			return true
		}
	}
	return false
}

func fetchCommunityCollectiblePermission(community *communities.Community, id thirdparty.CollectibleUniqueID) *communities.CommunityTokenPermission {
	// Permnission types of interest
	permissionTypes := []protobuf.CommunityTokenPermission_Type{
		protobuf.CommunityTokenPermission_BECOME_TOKEN_OWNER,
		protobuf.CommunityTokenPermission_BECOME_TOKEN_MASTER,
	}

	for _, permissionType := range permissionTypes {
		permissions := community.TokenPermissionsByType(permissionType)
		// See if any community permission matches the type we're looking for
		for _, permission := range permissions {
			if permissionContainsCollectible(permission, id) {
				return permission
			}
		}
	}

	return nil
}

func fetchCommunityImage(community *communities.Community) []byte {
	imageTypes := []string{
		images.LargeDimName,
		images.SmallDimName,
	}

	communityImages := community.Images()

	for _, imageType := range imageTypes {
		if pbImage, ok := communityImages[imageType]; ok {
			return pbImage.Payload
		}
	}

	return nil
}

func boolToString(value bool) string {
	if value {
		return "Yes"
	}
	return "No"
}

func getCollectibleCommunityTraits(token *communitiestoken.CommunityToken) []thirdparty.CollectibleTrait {
	if token == nil {
		return make([]thirdparty.CollectibleTrait, 0)
	}

	totalStr := infinityString
	availableStr := infinityString
	if !token.InfiniteSupply {
		totalStr = token.Supply.String()
		// TODO: calculate available supply. See services/communitytokens/api.go
		availableStr = totalStr
	}

	transferableStr := boolToString(token.Transferable)

	destructibleStr := boolToString(token.RemoteSelfDestruct)

	return []thirdparty.CollectibleTrait{
		{
			TraitType: "Symbol",
			Value:     token.Symbol,
		},
		{
			TraitType: "Total",
			Value:     totalStr,
		},
		{
			TraitType: "Available",
			Value:     availableStr,
		},
		{
			TraitType: "Transferable",
			Value:     transferableStr,
		},
		{
			TraitType: "Destructible",
			Value:     destructibleStr,
		},
	}
}

func obtainNodeKey(nodeConfig *params.NodeConfig) (*ecdsa.PrivateKey, error) {
	if nodeConfig.NodeKey != "" {
		return crypto.HexToECDSA(nodeConfig.NodeKey)
	}

	nodeKeyStr := os.Getenv("WAKUV2_NODE_KEY")
	if nodeKeyStr != "" {
		nodeKeyBytes, err := hexutil.Decode(nodeKeyStr)
		if err != nil {
			return nil, fmt.Errorf("failed to decode the go-waku private key: %v", err)
		}

		return crypto.ToECDSA(nodeKeyBytes)
	}

	return nil, nil
}

func (s *Service) ConnectionChanged(state connection.State) {
	s.connectionStateMu.Lock()
	s.lastConnectionState = state
	s.hasLastConnectionState = true
	messenger := s.currentMessenger()
	s.connectionStateMu.Unlock()

	if messenger != nil {
		messenger.ConnectionChanged(state)
	}
}
