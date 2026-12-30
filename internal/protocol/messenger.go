package protocol

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/google/uuid"
	"github.com/pkg/errors"
	"github.com/waku-org/sds-go-bindings/sds"
	otelattribute "go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/status-im/status-go/internal/connection"
	"github.com/status-im/status-go/internal/contracts"
	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	multiaccountscommon "github.com/status-im/status-go/internal/db/multiaccounts/common"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/images"
	"github.com/status-im/status-go/internal/instrumentation/trace"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/pkg/featureflags"
	"github.com/status-im/status-go/pkg/messaging"
	"github.com/status-im/status-go/pkg/messaging/types"

	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/communities"
	"github.com/status-im/status-go/internal/protocol/communities/archive"
	archivetypes "github.com/status-im/status-go/internal/protocol/communities/archive/types"
	"github.com/status-im/status-go/internal/protocol/ens"
	"github.com/status-im/status-go/internal/protocol/identity/alias"
	"github.com/status-im/status-go/internal/protocol/identity/identicon"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/pushnotificationclient"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/protocol/verification"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/pkg/services/browsers"
	ensservice "github.com/status-im/status-go/pkg/services/ens"
	localnotifications "github.com/status-im/status-go/pkg/services/local-notifications"
	mailserversDB "github.com/status-im/status-go/pkg/services/mailservers"
	"github.com/status-im/status-go/pkg/services/media"
	"github.com/status-im/status-go/pkg/services/wallet"

	_ "github.com/mmcdole/gofeed"
)

type PushNotificationServer interface {
	HandlePushNotificationQuery(publicKey *ecdsa.PublicKey, messageID []byte, query *protobuf.PushNotificationQuery) error
	HandlePushNotificationRequest(publicKey *ecdsa.PublicKey, messageID []byte, request *protobuf.PushNotificationRequest) error
	HandlePushNotificationRegistration(publicKey *ecdsa.PublicKey, payload []byte) error
}

const (
	PubKeyStringLength = 132

	publicChat  ChatContext = "public-chat"
	privateChat ChatContext = "private-chat"
)

// errors
var (
	ErrChatNotFoundError              = errors.New("Chat not found")
	ErrThreadFeatureDisabled          = errors.New("threads feature is disabled")
	ErrThreadsNotSupportedForChatType = errors.New("threads are not supported for this chat type")
	ErrThreadSenderRequired           = errors.New("thread sender is required")
)

const communityAdvertiseIntervalSecond int64 = 24 * 60 * 60

// messageCacheIntervalMs is how long we should keep processed messages in the cache, in ms
var messageCacheIntervalMs uint64 = 1000 * 60 * 60 * 48

// Keep application markers longer than the envelope cache to cover normal history catch-up.
const processedSDSMessageRetention = 30 * 24 * time.Hour

// Messenger is an entity managing chats and messages.
// It acts as a bridge between the application and encryption
// layers.
// It needs to expose an interface to manage installations
// because installations are managed by the user.
type Messenger struct {
	// The backend session the messenger runs in; its signals are sent in it.
	signalSession signal.Session
	config        *config
	identity      *ecdsa.PrivateKey
	signer        communities.MessageSigner
	messaging     *messaging.API
	sender        *common.MessageSender
	persistence   *sqlitePersistence
	ensVerifier   *ens.Verifier
	// ensMu serializes changes to a contact's claimed ENS name with applying verdicts to it.
	ensMu                     sync.Mutex
	pushNotificationClient    *pushnotificationclient.Client
	pushNotificationServer    PushNotificationServer
	communitiesManager        *communities.Manager
	archiveManager            archive.ArchiveService
	communitiesKeyDistributor communities.KeyDistributor
	accountsManager           AccountsManager
	mentionsManager           *MentionManager
	storeNodeRequestsManager  *StoreNodeRequestManager
	logger                    *zap.Logger
	threadLinkPreviewResolver func(string) (*common.LinkPreview, error)
	tracer                    trace.Tracer

	outputCSV bool
	csvFile   *os.File

	threadMuteMutex sync.Mutex
	// messageStatusMu serializes changes to the outgoing status of messages. It is
	// held until the change is signaled, so signals keep the order of the changes.
	messageStatusMu            sync.Mutex
	featureFlags               common.FeatureFlags
	shutdownTasks              []func() error
	shouldPublishContactCode   bool
	systemMessagesTranslations *systemMessageTranslationsMap
	allChats                   *chatMap
	selfContact                *contacts.Contact
	selfContactSubscriptions   []chan *SelfContactChangeEvent
	allContacts                *contactMap
	allInstallations           *installationMap
	installationMutex          sync.Mutex
	modifiedInstallations      *stringBoolMap
	installationID             string
	database                   *sql.DB
	multiAccounts              *multiaccounts.Database
	settings                   *accounts.Database
	account                    *multiaccounts.Account
	profileNameMutex           sync.Mutex
	mailserversDatabase        *mailserversDB.Database
	browserDatabase            *browsers.Database
	httpServer                 *media.Server

	started           bool
	paused            atomic.Bool
	quit              chan struct{}
	ctx               context.Context
	cancel            context.CancelFunc
	shutdownWaitGroup sync.WaitGroup

	curatedCommunitiesRefresh curatedCommunitiesRefresh

	importingCommunities                     map[string]bool
	importingChannels                        map[string]bool
	importRateLimiter                        *rate.Limiter
	communityEncryptionKeyRequestRateLimitMu sync.Mutex
	communityEncryptionKeyRequestLastServed  map[communityEncryptionKeyRequestRateLimitKey]time.Time
	importDelayer                            struct {
		wait chan struct{}
		once sync.Once
	}
	historicSyncMu           sync.Mutex
	historicSyncInFlight     bool
	historicSyncQueueMu      sync.Mutex
	historicSyncQueue        []historicSyncRequest
	historicSyncWorkerActive atomic.Bool
	// historicCatchUpDone is set once a cursor-based historic sync succeeds in
	// this session. Until then, persisted cursors may predate the app-off gap,
	// so windowed syncs and cursor advancement must not move them forward.
	historicCatchUpDone atomic.Bool
	// historicSyncTrigger wakes the worker after pending work is added.
	historicSyncTrigger  chan struct{}
	ratchetNotFoundDelay time.Duration

	sdsSyncMu             sync.Mutex
	lastCommunitySDSSyncs []communitySDSSyncRecord

	connectionState       connection.State
	connectionStateMu     sync.RWMutex
	contractMaker         *contracts.ContractMaker
	verificationDatabase  *verification.Persistence
	savedAddressesManager *wallet.SavedAddressesManager
	walletAPI             *wallet.API

	// TODO(samyoul) Determine if/how the remaining usage of this mutex can be removed
	mutex                     sync.Mutex
	handleMessagesMutex       sync.Mutex
	handleImportMessagesMutex sync.Mutex
	// Accessed under handleMessagesMutex.
	sdsValidationRetries      []pendingSDSValidationEnvelope
	sdsValidationRetryHashes  map[string]struct{}
	sdsValidationRetrySince   map[string]time.Time
	sdsValidationRetryBytes   int
	sdsValidationRetryTrigger chan struct{}

	// flag to disable checking #hasPairedDevices
	localPairing bool

	communityTokensService communities.CommunityTokensServiceInterface

	// used to track dispatched messages
	dispatchMessageTestCallback func(common.RawMessage)

	// used to track unhandled messages
	unhandledMessagesTracker func(*common.StatusMessage, error)

	// enables control over chat messages iteration
	retrievedMessagesIteratorFactory func(map[types.ChatFilter][]*types.ReceivedMessage) MessagesIterator
}

type EnvelopeEventsInterceptor struct {
	EnvelopeEventsHandler types.EnvelopeEventsHandler
	Messenger             *Messenger
}

type LatestContactRequest struct {
	MessageID           string
	ContactRequestState common.ContactRequestState
	ContactID           string
}

func (m *Messenger) GetOwnPrimaryName() (string, error) {
	ensName, err := m.settings.ENSName()
	if err != nil {
		return ensName, nil
	}
	return m.settings.DisplayName()
}

func (m *Messenger) ResolvePrimaryName(mentionID string) (string, error) {
	if mentionID == m.myHexIdentity() {
		return m.GetOwnPrimaryName()
	}
	contact, ok := m.allContacts.Load(mentionID)
	if !ok {
		var err error
		contact, err = contacts.BuildContactFromPkString(mentionID)
		if err != nil {
			return mentionID, err
		}
	}
	return contact.PrimaryName(), nil
}

// EnvelopeSent triggered when envelope delivered at least to 1 peer.
func (interceptor EnvelopeEventsInterceptor) EnvelopeSent(identifiers [][]byte) {
	if interceptor.Messenger != nil {
		interceptor.Messenger.messageStatusMu.Lock()
		defer interceptor.Messenger.messageStatusMu.Unlock()

		signalIDs := make([][]byte, 0, len(identifiers))
		for _, identifierBytes := range identifiers {
			messageID := cryptotypes.EncodeHex(identifierBytes)
			err := interceptor.Messenger.processSentMessage(messageID)
			if err != nil {
				interceptor.Messenger.logger.Info("messenger failed to process sent messages", zap.Error(err))
			}

			interceptor.Messenger.handleEditSent(messageID)

			message, err := interceptor.Messenger.MessageByID(messageID)
			if err != nil {
				interceptor.Messenger.logger.Error("failed to query message outgoing status", zap.Error(err))
				continue
			}
			if message.OutgoingStatus == common.OutgoingStatusDelivered || message.OutgoingStatus == common.OutgoingStatusExpired {
				// We don't want to send the signal if the message was already marked as delivered,
				// or while its edit is failed
				continue
			}
			signalIDs = append(signalIDs, identifierBytes)
		}
		interceptor.EnvelopeEventsHandler.EnvelopeSent(signalIDs)
	} else {
		// NOTE(rasom): In case if interceptor.Messenger is not nil and
		// some error occurred on processing sent message we don't want
		// to send envelop.sent signal to the client, thus `else` cause
		// is necessary.
		interceptor.EnvelopeEventsHandler.EnvelopeSent(identifiers)
	}
}

// EnvelopeExpired triggered when envelope is expired but wasn't delivered to any peer.
func (interceptor EnvelopeEventsInterceptor) EnvelopeExpired(identifiers [][]byte, err error) {
	if interceptor.Messenger != nil {
		interceptor.Messenger.reportFailedMessages(identifiers, err, interceptor.EnvelopeEventsHandler)
		return
	}
	interceptor.EnvelopeEventsHandler.EnvelopeExpired(identifiers, err)
}

// MailServerRequestCompleted triggered when the mailserver sends a message to notify that the request has been completed
func (interceptor EnvelopeEventsInterceptor) MailServerRequestCompleted(requestID cryptotypes.Hash, lastEnvelopeHash cryptotypes.Hash, cursor []byte, err error) {
	//we don't track mailserver requests in Messenger, so just redirect to handler
	interceptor.EnvelopeEventsHandler.MailServerRequestCompleted(requestID, lastEnvelopeHash, cursor, err)
}

// MailServerRequestExpired triggered when the mailserver request expires
func (interceptor EnvelopeEventsInterceptor) MailServerRequestExpired(hash cryptotypes.Hash) {
	//we don't track mailserver requests in Messenger, so just redirect to handler
	interceptor.EnvelopeEventsHandler.MailServerRequestExpired(hash)
}

func NewMessenger(
	identity *ecdsa.PrivateKey,
	messaging *messaging.API,
	installationID string,
	opts ...Option,
) (messenger *Messenger, err error) {
	c := messengerDefaultConfig()

	for _, opt := range opts {
		if err := opt(&c); err != nil {
			return nil, err
		}
	}

	logger := c.logger
	if c.logger == nil {
		var err error
		if logger, err = zap.NewDevelopment(); err != nil {
			return nil, errors.Wrap(err, "failed to create a logger")
		}
	}

	if c.systemMessagesTranslations == nil {
		c.systemMessagesTranslations = defaultSystemMessagesTranslations
	}

	// Configure the database.
	if c.appDb == nil {
		return nil, errors.New("database instance or database path needs to be provided")
	}
	database := c.appDb

	// Apply any post database creation changes to the database
	for _, opt := range c.afterDbCreatedHooks {
		if err := opt(&c); err != nil {
			return nil, err
		}
	}
	// Initialize push notification client
	pushNotificationClientPersistence := pushnotificationclient.NewPersistence(database)
	pushNotificationClientConfig := c.pushNotificationClientConfig
	if pushNotificationClientConfig == nil {
		pushNotificationClientConfig = &pushnotificationclient.Config{}
	}

	sender := common.NewMessageSender(identity, messaging, logger, c.tracer)

	sqlitePersistence := newSQLitePersistence(database)
	sqlitePersistence.threadClock = func() uint64 {
		if messaging == nil {
			return uint64(time.Now().UnixMilli())
		}
		return messaging.GetCurrentTime()
	}
	// Overriding until we handle different identities
	pushNotificationClientConfig.Identity = identity
	pushNotificationClientConfig.Logger = logger
	pushNotificationClientConfig.InstallationID = installationID

	pushNotificationClient := pushnotificationclient.New(pushNotificationClientPersistence, pushNotificationClientConfig, messaging, sender, sqlitePersistence)

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		if err != nil {
			cancel()
		}
	}()

	managerOptions := []communities.ManagerOption{
		communities.WithParentContext(ctx),
		communities.WithMessageSigner(c.signer),
	}

	var walletAPI *wallet.API
	if c.walletService != nil {
		walletAPI = wallet.NewAPI(c.walletService)
		managerOptions = append(managerOptions, communities.WithCollectiblesManager(walletAPI))
	} else if c.collectiblesManager != nil {
		managerOptions = append(managerOptions, communities.WithCollectiblesManager(c.collectiblesManager))
	}

	if c.tokenManager != nil {
		managerOptions = append(managerOptions, communities.WithTokenManager(c.tokenManager))
	}

	if c.tokenBalanceManager != nil {
		managerOptions = append(managerOptions, communities.WithTokenBalanceManager(c.tokenBalanceManager))
	}

	if c.networkManager != nil {
		managerOptions = append(managerOptions, communities.WithNetworkManager(c.networkManager))
	}

	if c.communityTokensService != nil {
		managerOptions = append(managerOptions, communities.WithCommunityTokensService(c.communityTokensService))
	}

	managerOptions = append(managerOptions, c.communityManagerOptions...)

	communitiesKeyDistributor := &CommunitiesKeyDistributorImpl{
		messaging: messaging,
		sender:    sender,
		tracer:    c.tracer,
	}

	communitiesManager, err := communities.NewManager(
		identity,
		installationID,
		database,
		logger,
		c.ensVerifier,
		c.communityTokensService,
		messaging,
		messaging,
		communitiesKeyDistributor,
		c.httpServer,
		managerOptions...,
	)
	if err != nil {
		return nil, err
	}

	amc := &archivetypes.ArchiveManagerConfig{
		TorrentConfig:      c.torrentConfig,
		LogosStorageConfig: c.logosStorageConfig,
		Logger:             logger,
		Persistence:        communitiesManager.GetPersistence(),
		Messaging:          messaging,
		Identity:           identity,
		Publisher:          communitiesManager,
	}

	// Depending on the OS go will choose whether to use the "communities/manager_archive_nop.go" or
	// "communities/manager_archive.go" version of this function based on the build instructions for those files.
	// See those file for more details.
	archiveManager := archive.NewArchiveManager(amc)

	settings, err := accounts.NewDB(database)
	if err != nil {
		return nil, err
	}

	savedAddressesManager := wallet.NewSavedAddressesManager(c.walletDb)

	selfContact, err := contacts.BuildSelfContact(identity, settings, c.multiAccount, c.account)
	if err != nil {
		return nil, fmt.Errorf("failed to build contact of ourself: %w", err)
	}

	messenger = &Messenger{
		signalSession:              signal.CurrentSession(),
		config:                     &c,
		identity:                   identity,
		messaging:                  messaging,
		sender:                     sender,
		persistence:                sqlitePersistence,
		communityTokensService:     c.communityTokensService,
		pushNotificationClient:     pushNotificationClient,
		pushNotificationServer:     c.pushNotificationServer,
		communitiesManager:         communitiesManager,
		communitiesKeyDistributor:  communitiesKeyDistributor,
		archiveManager:             archiveManager,
		accountsManager:            c.accountsManager,
		ensVerifier:                c.ensVerifier,
		signer:                     c.signer,
		featureFlags:               c.featureFlags,
		systemMessagesTranslations: c.systemMessagesTranslations,
		allChats:                   new(chatMap),
		selfContact:                selfContact,
		allContacts: &contactMap{
			logger: logger,
			me:     selfContact,
		},
		allInstallations:                        new(installationMap),
		installationID:                          installationID,
		modifiedInstallations:                   new(stringBoolMap),
		database:                                database,
		multiAccounts:                           c.multiAccount,
		settings:                                settings,
		verificationDatabase:                    verification.NewPersistence(database),
		mailserversDatabase:                     c.mailserversDatabase,
		account:                                 c.account,
		quit:                                    make(chan struct{}),
		historicSyncTrigger:                     make(chan struct{}, 1),
		sdsValidationRetryTrigger:               make(chan struct{}, 1),
		ctx:                                     ctx,
		cancel:                                  cancel,
		importingCommunities:                    make(map[string]bool),
		importingChannels:                       make(map[string]bool),
		importRateLimiter:                       rate.NewLimiter(rate.Every(importSlowRate), 1),
		communityEncryptionKeyRequestLastServed: make(map[communityEncryptionKeyRequestRateLimitKey]time.Time),
		importDelayer: struct {
			wait chan struct{}
			once sync.Once
		}{wait: make(chan struct{})},
		ratchetNotFoundDelay: 1 * time.Hour,
		browserDatabase:      c.browserDatabase,
		httpServer:           c.httpServer,
		shutdownTasks: []func() error{
			pushNotificationClient.Stop,
			communitiesManager.Stop,
			func() error {
				if messenger.archiveManager == nil {
					return nil
				}
				return messenger.archiveManager.Stop()
			},
		},
		logger:                           logger,
		tracer:                           c.tracer,
		savedAddressesManager:            savedAddressesManager,
		retrievedMessagesIteratorFactory: NewDefaultMessagesIterator,
	}

	if c.rpcClient != nil {
		messenger.contractMaker = contracts.NewContractMaker(c.rpcClient)
	}

	communitiesManager.SetMemberProfileProvider(messenger.allContacts)
	if err := messenger.messaging.SetSDSAuthorizer(communitySDSAuthorizer{messenger: messenger}); err != nil {
		return nil, errors.Wrap(err, "failed to configure community SDS authorization")
	}
	messenger.mentionsManager = NewMentionManager(messenger)
	messenger.storeNodeRequestsManager = NewStoreNodeRequestManager(messenger)

	if c.walletService != nil {
		messenger.walletAPI = walletAPI
	}

	if c.outputMessagesCSV {
		messenger.outputCSV = c.outputMessagesCSV
		csvFile, err := os.Create("messages-" + fmt.Sprint(time.Now().Unix()) + ".csv")
		if err != nil {
			return nil, err
		}

		_, err = csvFile.Write([]byte("timestamp\tmessageID\tfrom\ttopic\tchatID\tmessageType\tmessage\n"))
		if err != nil {
			return nil, err
		}

		messenger.csvFile = csvFile
		messenger.shutdownTasks = append(messenger.shutdownTasks, csvFile.Close)
	}

	if c.ensVerifier != nil {
		messenger.shutdownTasks = append(messenger.shutdownTasks, c.ensVerifier.Stop)
	}

	if c.envelopeEventsConfig != nil {
		interceptor := EnvelopeEventsInterceptor{c.envelopeEventsConfig.EnvelopeEventsHandler, messenger}
		err := messenger.messaging.SetEnvelopeEventsHandler(interceptor)
		if err != nil {
			logger.Info("Unable to set envelopes event handler", zap.Error(err))
		}
	}

	return messenger, nil
}

func (m *Messenger) SetupArchiveManager(amc *archivetypes.ArchiveManagerConfig) {
	if amc.Logger == nil {
		amc.Logger = m.logger
	}
	if amc.Persistence == nil {
		amc.Persistence = m.communitiesManager.GetPersistence()
	}
	if amc.Messaging == nil {
		amc.Messaging = m.messaging
	}
	if amc.Identity == nil {
		amc.Identity = m.identity
	}
	if amc.Publisher == nil {
		amc.Publisher = m.communitiesManager
	}

	m.archiveManager = archive.NewArchiveManager(amc)
}

// Caller must hold m.messageStatusMu.
func (m *Messenger) processSentMessage(id string) error {
	rawMessage, err := m.persistence.RawMessageByID(id)
	// If we have no raw message, we create a temporary one, so that
	// the sent status is preserved
	if err == sql.ErrNoRows || rawMessage == nil {
		rawMessage = &common.RawMessage{
			ID:          id,
			MessageType: protobuf.ApplicationMetadataMessage_CHAT_MESSAGE,
		}
	} else if err != nil {
		return errors.Wrapf(err, "Can't get raw message with id %v", id)
	}

	rawMessage.Sent = true

	err = m.persistence.SaveRawMessage(rawMessage)
	if err != nil {
		return errors.Wrapf(err, "Can't save raw message marked as sent")
	}

	if m.hasFailedEdit(id) {
		return nil
	}
	return m.UpdateMessageOutgoingStatus(id, common.OutgoingStatusSent)
}

func (m *Messenger) SetPaused(paused bool) {
	now := m.historicSyncNow()
	wasPaused := m.paused.Swap(paused)
	if paused && !wasPaused {
		m.advanceHistoryCursors(now)
	}
	if m.ensVerifier != nil {
		m.ensVerifier.SetPaused(paused)
	}
	if m.pushNotificationClient != nil {
		if paused {
			m.pushNotificationClient.Offline()
		} else {
			m.pushNotificationClient.Online()
		}
	}
	if m.messaging != nil {
		if paused {
			m.messaging.PauseTransport()
		} else {
			m.messaging.ResumeTransport()
		}
		if err := m.messaging.PauseDataSync(paused); err != nil {
			m.logger.Warn("failed to pause data sync", zap.Error(err))
		}
	}
	if !paused {
		if m.httpServer != nil {
			m.httpServer.ToForeground()
		}
		if wasPaused {
			m.notifyHistoricSyncWorker()
		}
	} else if m.httpServer != nil {
		m.httpServer.ToBackground()
	}
	// ToDo: the current ArchiveManager does not provide SetPaused method yet
	// if m.archiveManager != nil {
	// 	m.archiveManager.SetPaused(paused)
	// }
}

func (m *Messenger) isPaused() bool {
	return m.paused.Load()
}

func (m *Messenger) Start() (*MessengerResponse, error) {
	if m.started {
		return nil, errors.New("messenger already started")
	}
	m.started = true

	m.sender.Start()
	m.watchReliabilityDeliveryEvents()

	err := m.InitFilters()
	if err != nil {
		return nil, err
	}

	now := time.Now().UnixMilli()
	if err := m.settings.CheckAndDeleteExpiredKeypairsAndAccounts(uint64(now)); err != nil {
		return nil, err
	}

	m.logger.Info("starting messenger", zap.String("identity", cryptotypes.EncodeHex(crypto.FromECDSAPub(&m.identity.PublicKey))))

	// Start push notification client
	if m.pushNotificationClient != nil {
		m.handlePushNotificationClientRegistrations(m.pushNotificationClient.SubscribeToRegistrations())

		if err := m.pushNotificationClient.Start(); err != nil {
			return nil, err
		}
	}

	var ensSubscription chan []*ens.VerificationRecord
	if m.ensVerifier != nil {
		m.ensVerifier.SetPriority(func(publicKey string) bool {
			contact, ok := m.allContacts.Load(publicKey)
			return ok && contact.Added()
		})
		ensSubscription = m.ensVerifier.Subscribe()

		// Subscribe
		if err := m.ensVerifier.Start(); err != nil {
			return nil, err
		}
	}

	if err := m.communitiesManager.Start(); err != nil {
		return nil, err
	}

	m.handleEncryptionLayerSubscriptions(m.messaging.EncryptionSubscriptions())
	m.handleCommunitiesSubscription(m.communitiesManager.Subscribe())
	m.handleCommunitiesHistoryArchivesSubscription(m.communitiesManager.Subscribe())
	m.updateCommunitiesActiveMembersPeriodically()
	m.schedulePublishGrantsForControlledCommunities()
	m.handleENSVerificationSubscription(ensSubscription)
	m.watchConnectionChange()
	m.startHistoricSyncWorker()
	m.startHistoryReconciliationLoop()
	m.startHistoryCursorMonitor()
	m.watchChatsToUnmute()
	m.watchCommunitiesToUnmute()
	m.startThreadArchiveLoop()
	m.watchExpiredMessages()
	m.watchIdentityImageChanges()
	m.watchPendingCommunityRequestToJoin()
	m.broadcastLatestUserStatus()
	m.timeoutAutomaticStatusUpdates()
	m.startSyncSettingsLoop()
	m.startSettingsChangesLoop()
	m.startCommunityRekeyLoop()
	m.startRequestMissingCommunityChannelsHRKeysLoop()

	if err := m.cleanTopics(); err != nil {
		return nil, err
	}
	response := &MessengerResponse{}

	if m.config.enablePinnedBootstrap {
		go func() {
			defer panics.LogOnPanic()

			if err := m.bootstrapPinnedCommunities(); err != nil {
				m.logger.Warn("failed to bootstrap pinned communities", zap.Error(err))
			}
		}()
	}

	// Request any history missed while offline. The storenodes are resolved from
	// the fleet inside the waku node at startup, so they are already configured
	// by now. This is the cycle-free replacement for the storenode-availability
	// signal (OnStorenodeAvailable) that previously triggered the sync.
	m.asyncRequestAllHistoricMessages()

	controlledCommunities, err := m.communitiesManager.Controlled()
	if err != nil {
		return nil, err
	}

	if m.archiveManager.IsStarted() {
		m.shutdownWaitGroup.Add(1)
		go func() {
			defer panics.LogOnPanic()
			defer m.shutdownWaitGroup.Done()
			m.InitHistoryArchiveTasks(controlledCommunities)
		}()
	}

	for _, c := range controlledCommunities {
		if c.Joined() && c.HasTokenPermissions() {
			m.communitiesManager.StartMembersReevaluationLoop(c.ID(), false)
		}
	}

	go m.startHistoryArchivesImportLoop()

	if m.httpServer != nil {
		err = m.httpServer.Start()
		if err != nil {
			return nil, err
		}
	}

	err = m.GarbageCollectRemovedBookmarks()
	if err != nil {
		return nil, err
	}

	err = m.garbageCollectRemovedSavedAddresses()
	if err != nil {
		return nil, err
	}

	displayName, err := m.settings.DisplayName()
	if err != nil {
		return nil, err
	}
	if err := common.ValidateDisplayName(&displayName); err != nil {
		// Somehow a wrong display name was saved. We need to update it so that others accept our messages
		pubKey, err := m.settings.GetPublicKey()
		if err != nil {
			return nil, err
		}
		replacementDisplayName := pubKey[:12]
		m.logger.Warn("unaccepted display name was saved to the setting, reverting to pubkey substring", zap.String("displayName", displayName), zap.String("replacement", replacementDisplayName))

		if err := m.SetDisplayName(replacementDisplayName); err != nil {
			// We do not return the error as we do not want to block the login for it
			m.logger.Warn("error setting display name", zap.Error(err))
		}
	}

	m.refreshProfileName()

	if featureflags.EnableSDSPeriodicSync {
		m.startSDSPeriodicSync()
	}
	return response, nil
}

func (m *Messenger) startHistoryArchivesImportLoop() {
	defer panics.LogOnPanic()
	joinedCommunities, err := m.communitiesManager.Joined()
	if err != nil {
		m.logger.Error("failed to get joined communities", zap.Error(err))
		return
	}

	for _, joinedCommunity := range joinedCommunities {
		// resume importing message history archives in case
		// imports have been interrupted previously
		err := m.resumeHistoryArchivesImport(joinedCommunity.ID())
		if err != nil {
			m.logger.Error("failed to resume history archives import", zap.Error(err))
			continue
		}
	}
	m.enableHistoryArchivesImportAfterDelay()
}

func (m *Messenger) SetMediaServer(server *media.Server) {
	m.httpServer = server
	m.communitiesManager.SetMediaServer(server)
}

func (m *Messenger) IdentityPublicKey() *ecdsa.PublicKey {
	return &m.identity.PublicKey
}

func (m *Messenger) IdentityPublicKeyCompressed() []byte {
	return crypto.CompressPubkey(m.IdentityPublicKey())
}

func (m *Messenger) IdentityPublicKeyString() string {
	return cryptotypes.EncodeHex(crypto.FromECDSAPub(m.IdentityPublicKey()))
}

// cleanTopics remove any topic that does not have a Listen flag set
func (m *Messenger) cleanTopics() error {
	if m.mailserversDatabase == nil {
		return nil
	}
	var filters types.ChatFilters
	for _, f := range m.messaging.ChatFilters() {
		if f.IsListening() && !f.IsEphemeral() {
			filters = append(filters, f)
		}
	}

	m.logger.Debug("keeping topics", zap.Any("filters", filters))

	return m.mailserversDatabase.SetTopics(filters)
}

// handle connection change is called each time we go from offline/online or viceversa
func (m *Messenger) handleConnectionChange(online bool) {
	// Update pushNotificationClient
	if m.pushNotificationClient != nil {
		if !online {
			m.pushNotificationClient.Offline()
		} else if !m.isPaused() { // SetPaused(false) starts its loops
			m.pushNotificationClient.Online()
		}
	}

	// Update torrent manager
	m.archiveManager.SetOnline(online)

	// Publish contact code
	if online && m.shouldPublishContactCode {
		if err := m.publishContactCode(); err != nil {
			m.logger.Error("could not publish on contact code", zap.Error(err))
		}
		m.shouldPublishContactCode = false
	}

	// Update ENS verifier
	if m.ensVerifier != nil {
		m.ensVerifier.SetOnline(online)
	}
}

func (m *Messenger) Online() bool {
	if !m.started {
		return false
	}

	if m.config.onlineChecker != nil {
		return m.config.onlineChecker()
	}

	return m.messaging.Online()
}

func (m *Messenger) buildContactCodeAdvertisement() (*protobuf.ContactCodeAdvertisement, error) {
	if m.pushNotificationClient == nil || !m.pushNotificationClient.Enabled() {
		return nil, nil
	}
	m.logger.Debug("adding push notification info to contact code bundle")
	info, err := m.pushNotificationClient.MyPushNotificationQueryInfo()
	if err != nil {
		return nil, err
	}
	if len(info) == 0 {
		return nil, nil
	}
	return &protobuf.ContactCodeAdvertisement{
		PushNotificationInfo: info,
	}, nil
}

// publishContactCode sends a public message wrapped in the encryption
// layer, which will propagate our bundle
func (m *Messenger) publishContactCode() error {
	// Published once the messenger, started, goes online.
	if !m.started {
		m.shouldPublishContactCode = true
		return nil
	}
	m.logger.Debug("sending contact code")

	ctx, span := m.tracer.Start(context.Background(), "Messenger.publishContactCode")
	defer span.End()

	var payload []byte
	contactCodeAdvertisement, err := m.buildContactCodeAdvertisement()
	if err != nil {
		m.logger.Error("could not build contact code advertisement", zap.Error(err))
	}

	if contactCodeAdvertisement == nil {
		contactCodeAdvertisement = &protobuf.ContactCodeAdvertisement{}
	}

	err = m.attachChatIdentity(contactCodeAdvertisement)
	if err != nil {
		return err
	}

	if contactCodeAdvertisement.ChatIdentity != nil {
		m.logger.Debug("attached chat identity", zap.Int("images len", len(contactCodeAdvertisement.ChatIdentity.Images)))
	} else {
		m.logger.Debug("no attached chat identity")
	}

	span.SetAttributes(
		otelattribute.Bool("chatIdentityAttached", contactCodeAdvertisement.ChatIdentity != nil),
	)

	payload, err = proto.Marshal(contactCodeAdvertisement)
	if err != nil {
		return err
	}

	contactCodeTopic := messaging.ContactCodeTopic(&m.identity.PublicKey)
	rawMessage := common.RawMessage{
		LocalChatID: contactCodeTopic,
		MessageType: protobuf.ApplicationMetadataMessage_CONTACT_CODE_ADVERTISEMENT,
		Payload:     payload,
		Priority:    &types.LowPriority,
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	_, err = m.sender.SendPublic(ctx, contactCodeTopic, rawMessage)
	if err != nil {
		m.logger.Warn("failed to send a contact code", zap.Error(err))
	}

	joinedCommunities, err := m.communitiesManager.Joined()
	if err != nil {
		return err
	}
	for _, community := range joinedCommunities {
		rawMessage.LocalChatID = community.MemberUpdateChannelID()
		rawMessage.PubsubTopic = community.PubsubTopic()
		_, err = m.sender.SendPublic(ctx, rawMessage.LocalChatID, rawMessage)
		if err != nil {
			return err
		}
	}

	m.logger.Debug("contact code sent")
	return err
}

// contactCodeAdvertisement attaches a protobuf.ChatIdentity to the given protobuf.ContactCodeAdvertisement,
// if the `shouldPublish` conditions are met
func (m *Messenger) attachChatIdentity(cca *protobuf.ContactCodeAdvertisement) error {
	contactCodeTopic := messaging.ContactCodeTopic(&m.identity.PublicKey)
	shouldPublish, err := m.shouldPublishChatIdentity(contactCodeTopic)
	if err != nil {
		return err
	}

	if !shouldPublish {
		return nil
	}

	cca.ChatIdentity, err = m.createChatIdentity(privateChat)
	if err != nil {
		return err
	}

	img, err := m.multiAccounts.GetIdentityImage(m.account.KeyUID, images.SmallDimName)
	if err != nil {
		return err
	}

	displayName, err := m.settings.DisplayName()
	if err != nil {
		return err
	}

	bio, err := m.settings.Bio()
	if err != nil {
		return err
	}

	profileShowcase, err := m.GetProfileShowcaseForSelfIdentity()
	if err != nil {
		return err
	}

	identityHash, err := m.getIdentityHash(displayName, bio, img, profileShowcase, multiaccountscommon.IDToColorFallbackToBlue(cca.ChatIdentity.CustomizationColor))
	if err != nil {
		return err
	}

	err = m.persistence.SaveWhenChatIdentityLastPublished(contactCodeTopic, identityHash)
	if err != nil {
		return err
	}

	return nil
}

// handleStandaloneChatIdentity sends a standalone ChatIdentity message to a public or private channel if the publish criteria is met
func (m *Messenger) handleStandaloneChatIdentity(chat *Chat) error {
	if chat.ChatType != ChatTypePublic && chat.ChatType != ChatTypeOneToOne {
		return nil
	}
	shouldPublishChatIdentity, err := m.shouldPublishChatIdentity(chat.ID)
	if err != nil {
		return err
	}
	if !shouldPublishChatIdentity {
		return nil
	}

	chatContext := GetChatContextFromChatType(chat.ChatType)

	ci, err := m.createChatIdentity(chatContext)
	if err != nil {
		return err
	}

	payload, err := proto.Marshal(ci)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		MessageType: protobuf.ApplicationMetadataMessage_CHAT_IDENTITY,
		Payload:     payload,
		Priority:    &types.LowPriority,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if chat.ChatType == ChatTypePublic {
		_, err = m.sender.SendPublic(ctx, chat.ID, rawMessage)
		if err != nil {
			return err
		}
	} else {
		pk, err := chat.PublicKey()
		if err != nil {
			return err
		}
		_, err = m.sender.SendPrivate(ctx, pk, &rawMessage)
		if err != nil {
			return err
		}

	}

	img, err := m.multiAccounts.GetIdentityImage(m.account.KeyUID, images.SmallDimName)
	if err != nil {
		return err
	}

	displayName, err := m.settings.DisplayName()
	if err != nil {
		return err
	}

	bio, err := m.settings.Bio()
	if err != nil {
		return err
	}

	profileShowcase, err := m.GetProfileShowcaseForSelfIdentity()
	if err != nil {
		return err
	}

	identityHash, err := m.getIdentityHash(displayName, bio, img, profileShowcase, multiaccountscommon.IDToColorFallbackToBlue(ci.CustomizationColor))
	if err != nil {
		return err
	}

	err = m.persistence.SaveWhenChatIdentityLastPublished(chat.ID, identityHash)
	if err != nil {
		return err
	}

	return nil
}

func (m *Messenger) getIdentityHash(displayName, bio string, img *images.IdentityImage, profileShowcase *protobuf.ProfileShowcase, customizationColor multiaccountscommon.CustomizationColor) ([]byte, error) {
	profileShowcaseData, err := proto.Marshal(profileShowcase)
	if err != nil {
		return []byte{}, err
	}

	if img == nil {
		return crypto.Keccak256([]byte(displayName), []byte(bio), profileShowcaseData, []byte(customizationColor)), nil
	}

	return crypto.Keccak256(img.Payload, []byte(displayName), []byte(bio), profileShowcaseData, []byte(customizationColor)), nil
}

// shouldPublishChatIdentity returns true if the last time the ChatIdentity was attached was more than 24 hours ago
func (m *Messenger) shouldPublishChatIdentity(chatID string) (bool, error) {
	if m.account == nil {
		return false, nil
	}

	// Check we have at least one image or a display name
	img, err := m.multiAccounts.GetIdentityImage(m.account.KeyUID, images.SmallDimName)
	if err != nil {
		return false, err
	}

	displayName, err := m.settings.DisplayName()
	if err != nil {
		return false, err
	}

	if img == nil && displayName == "" {
		return false, nil
	}

	lp, hash, err := m.persistence.GetWhenChatIdentityLastPublished(chatID)
	if err != nil {
		return false, err
	}

	bio, err := m.settings.Bio()
	if err != nil {
		return false, err
	}

	profileShowcase, err := m.GetProfileShowcaseForSelfIdentity()
	if err != nil {
		return false, err
	}

	identityHash, err := m.getIdentityHash(displayName, bio, img, profileShowcase, m.account.GetCustomizationColor())
	if err != nil {
		return false, err
	}

	if !bytes.Equal(hash, identityHash) {
		return true, nil
	}

	// Note: If Alice does not add bob as a contact she will not update her contact code with images
	return lp == 0 || time.Now().Unix()-lp > 24*60*60, nil
}

// createChatIdentity creates a context based protobuf.ChatIdentity.
// context 'public-chat' will attach only the 'thumbnail' IdentityImage
// context 'private-chat' will attach all IdentityImage
func (m *Messenger) createChatIdentity(context ChatContext) (*protobuf.ChatIdentity, error) {
	m.logger.Info("called createChatIdentity",
		zap.String("account keyUID", m.account.KeyUID),
		zap.String("context", string(context)),
	)

	displayName, err := m.settings.DisplayName()
	if err != nil {
		return nil, err
	}

	bio, err := m.settings.Bio()
	if err != nil {
		return nil, err
	}

	profileShowcase, err := m.GetProfileShowcaseForSelfIdentity()
	if err != nil {
		return nil, err
	}

	ci := &protobuf.ChatIdentity{
		Clock:              m.getTimesource().GetCurrentTime(),
		EnsName:            "", // TODO add ENS name handling to dedicate PR
		DisplayName:        displayName,
		Description:        bio,
		ProfileShowcase:    profileShowcase,
		CustomizationColor: m.account.GetCustomizationColorID(),
	}

	err = m.attachIdentityImagesToChatIdentity(context, ci)
	if err != nil {
		return nil, err
	}

	return ci, nil
}

// adaptIdentityImageToProtobuf Adapts a images.IdentityImage to protobuf.IdentityImage
func (m *Messenger) adaptIdentityImageToProtobuf(img *images.IdentityImage) *protobuf.IdentityImage {
	return &protobuf.IdentityImage{
		Payload:     img.Payload,
		SourceType:  protobuf.IdentityImage_RAW_PAYLOAD, // TODO add ENS avatar handling to dedicated PR
		ImageFormat: images.GetProtobufImageFormat(img.Payload),
	}
}

func (m *Messenger) attachIdentityImagesToChatIdentity(context ChatContext, ci *protobuf.ChatIdentity) error {
	s, err := m.getSettings()
	if err != nil {
		return err
	}

	if s.ProfilePicturesShowTo == settings.ProfilePicturesShowToNone {
		m.logger.Info(fmt.Sprintf("settings.ProfilePicturesShowTo is set to '%d', skipping attaching IdentityImages", s.ProfilePicturesShowTo))
		return nil
	}

	ciis := make(map[string]*protobuf.IdentityImage)

	switch context {
	case publicChat:
		m.logger.Info(fmt.Sprintf("handling %s ChatIdentity", context))

		img, err := m.multiAccounts.GetIdentityImage(m.account.KeyUID, images.SmallDimName)
		if err != nil {
			return err
		}

		if img == nil {
			return nil
		}

		ciis[images.SmallDimName] = m.adaptIdentityImageToProtobuf(img)
		ci.Images = ciis

	case privateChat:
		m.logger.Info(fmt.Sprintf("handling %s ChatIdentity", context))

		imgs, err := m.multiAccounts.GetIdentityImages(m.account.KeyUID)
		if err != nil {
			return err
		}

		for _, img := range imgs {
			ciis[img.Name] = m.adaptIdentityImageToProtobuf(img)
		}
		ci.Images = ciis

	default:
		return fmt.Errorf("unknown ChatIdentity context '%s'", context)
	}

	if s.ProfilePicturesShowTo == settings.ProfilePicturesShowToContactsOnly {
		err := EncryptIdentityImagesWithContactPubKeys(ci.Images, m)
		if err != nil {
			return err
		}
	}

	return nil
}

// handleInstallations adds the installations in the installations map
func (m *Messenger) handleInstallations(installations []*types.Installation) {
	m.installationMutex.Lock()
	defer m.installationMutex.Unlock()

	for _, installation := range installations {
		if installation.Identity == contacts.ContactIDFromPublicKey(&m.identity.PublicKey) {
			if _, ok := m.allInstallations.Load(installation.ID); !ok {
				m.allInstallations.Store(installation.ID, cloneInstallation(installation))
				m.modifiedInstallations.Store(installation.ID, true)
			}
		}
	}
}

func (m *Messenger) handleInstallationActivities(activities []types.InstallationActivity, response *MessengerResponse) {
	m.installationMutex.Lock()
	defer m.installationMutex.Unlock()

	for _, activity := range activities {
		installation, ok := m.allInstallations.Load(activity.InstallationID)
		if !ok || installation == nil || activity.Timestamp <= installation.Timestamp {
			continue
		}
		updated := *installation
		updated.Timestamp = activity.Timestamp
		m.allInstallations.Store(activity.InstallationID, &updated)
		response.AddInstallation(&updated)
	}
}

// handleEncryptionLayerSubscriptions handles events from the encryption layer
func (m *Messenger) handleEncryptionLayerSubscriptions(subscriptions *types.EncryptionSubscriptions) {
	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		for {
			select {
			case <-m.quit:
				return
			case <-m.ctx.Done():
				return
			case <-subscriptions.SendContactCode:
				if err := m.publishContactCode(); err != nil {
					m.logger.Error("failed to publish contact code", zap.Error(err))
				}
				// we also piggy-back to clean up cached messages
				now := m.getTimesource().GetCurrentTime()
				if err := m.messaging.CleanMessagesProcessed(now - messageCacheIntervalMs); err != nil {
					m.logger.Error("failed to clean processed messages", zap.Error(err))
				}
				if retention := uint64(processedSDSMessageRetention.Milliseconds()); now > retention {
					if err := m.persistence.CleanProcessedSDSMessages(now - retention); err != nil {
						m.logger.Error("failed to clean processed SDS messages", zap.Error(err))
					}
				}

			case keys := <-subscriptions.NewHashRatchetKeys:
				if m.communitiesManager == nil {
					continue
				}
				if err := m.communitiesManager.NewHashRatchetKeys(keys); err != nil {
					m.logger.Error("failed to invalidate cache for decrypted communities", zap.Error(err))
				}
			case <-subscriptions.Quit:
				m.logger.Debug("quitting encryption subscription loop")
				return
			}
		}
	}()
}

func (m *Messenger) handleENSVerified(records []*ens.VerificationRecord) {
	m.ensMu.Lock()
	defer m.ensMu.Unlock()
	var contacts []*contacts.Contact
	for _, record := range records {
		m.logger.Info("handling record", zap.Any("record", record))
		contact, ok := m.allContacts.Load(record.PublicKey)
		if !ok {
			m.logger.Info("contact not found")
			continue
		}
		if contact.EnsName != record.Name {
			// The contact has since claimed another name.
			continue
		}
		if contact.ENSVerified == record.Verified {
			continue
		}

		contact.ENSVerified = record.Verified
		contacts = append(contacts, contact)
	}

	m.logger.Info("handled records", zap.Any("contacts", contacts))
	if len(contacts) == 0 {
		return
	}
	if err := m.persistence.SaveContacts(contacts); err != nil {
		m.logger.Error("failed to save contacts", zap.Error(err))
		return
	}

	m.PublishMessengerResponse(&MessengerResponse{Contacts: contacts})
}

func (m *Messenger) handleENSVerificationSubscription(c chan []*ens.VerificationRecord) {
	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		for {
			select {
			case records, more := <-c:
				if !more {
					m.logger.Info("No more records, quitting")
					return
				}
				if len(records) != 0 {
					m.logger.Info("handling records", zap.Any("records", records))
					m.handleENSVerified(records)
				}
			case <-m.quit:
				return
			}
		}
	}()
}

// watchConnectionChange checks the connection status and call handleConnectionChange when this changes
func (m *Messenger) watchConnectionChange() {
	state := m.Online()
	// lastCheck, sleepDetention and keepAlive help recognize system sleep, a gap
	// that Waku cannot observe while the process is suspended.
	lastCheck := time.Now()
	lastHistoryCheck := m.historicSyncNow()
	sleepDetention := 20 * time.Second
	keepAlivePeriod := 15 * time.Second // must be lower than sleepDetention

	processNewState := func(newState bool) {
		now := time.Now()
		historyNow := m.historicSyncNow()
		previousCheck := lastHistoryCheck
		force := now.Sub(lastCheck) > sleepDetention
		lastCheck = now
		lastHistoryCheck = historyNow
		if !force && state == newState {
			return
		}
		wasOnline := state
		state = newState
		m.logger.Debug("connection changed", zap.Bool("online", state), zap.Bool("force", force))
		m.handleConnectionChange(state)
		if !m.isPaused() && newState {
			switch {
			case wasOnline && force && previousCheck.Before(historyNow):
				// The process did not observe connectivity during this interval
				// (typically system sleep), so treat it as unreliable.
				m.asyncRequestHistoricMessages(types.HistoryReconcileWindow{From: previousCheck, To: historyNow})
			}
			m.notifyHistoricSyncWorker()
		}
	}

	subscribedConnectionStatus := func(subscription types.ConnectionStatusSubscription) {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		defer subscription.Unsubscribe()
		ticker := time.NewTicker(keepAlivePeriod)
		defer ticker.Stop()
		// Sentinel outside the valid enum range so the first event always emits.
		lastConnState := types.ConnectionState(-1)
		for {
			select {
			case status := <-subscription.C():
				if status.State != lastConnState {
					lastConnState = status.State
					m.signalSession.SendConnectionStatusChange(status)
				}
				processNewState(status.IsOnline)
			case <-ticker.C:
				if m.isPaused() {
					continue
				}
				processNewState(m.Online())
			case <-m.quit:
				return
			}
		}
	}

	m.logger.Debug("watching connection changes")
	m.handleConnectionChange(state)

	subscription, err := m.messaging.SubscribeToConnStatusChanges()
	if err != nil {
		m.logger.Error("failed to subscribe to connection status changes", zap.Error(err))
		return
	}

	m.shutdownWaitGroup.Add(1)
	go subscribedConnectionStatus(subscription)
}

// watchChatsToUnmute checks every minute to unmute expired chats and threads.
func (m *Messenger) watchChatsToUnmute() {
	m.logger.Debug("Checking for chats to unmute every minute")
	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		for {
			if m.isPaused() {
				select {
				case <-time.After(time.Minute):
				case <-m.quit:
					return
				}
				continue
			}

			// Execute the check immediately upon starting
			response := &MessengerResponse{}
			currTime := time.Now()

			m.allChats.Range(func(chatID string, c *Chat) bool {
				chatMuteTill := c.MuteTill
				if currTime.After(chatMuteTill) && !chatMuteTill.Equal(time.Time{}) && c.Muted {
					err := m.persistence.UnmuteChat(c.ID)
					if err != nil {
						m.logger.Warn("watchChatsToUnmute error", zap.Any("Couldn't unmute chat", err))
						return false
					}
					c.Muted = false
					c.MuteTill = time.Time{}
					response.AddChat(c)
				}
				return true
			})

			if m.featureFlags.Threads {
				if err := m.unmuteExpiredThreads(currTime, response); err != nil {
					m.logger.Warn("watchChatsToUnmute error", zap.Error(err))
				}
			}

			if !response.IsEmpty() {
				m.signalSession.SendNewMessages(response)
			}

			// Calculate the time until the next whole minute
			now := time.Now()
			waitDuration := time.Until(now.Truncate(time.Minute).Add(time.Minute))

			// Wait until the next minute
			select {
			case <-time.After(waitDuration):
				// Continue to next iteration
			case <-m.quit:
				return
			}
		}
	}()
}

// watchCommunitiesToUnmute checks every minute to identify and unmute communities that should no longer be muted.
func (m *Messenger) watchCommunitiesToUnmute() {
	logger := m.logger.Named("watchCommunitiesToUnmute")
	logger.Debug("starting")

	check := func() {
		response, err := m.CheckCommunitiesToUnmute()
		if err != nil {
			logger.Warn("couldn't check communities to unmute", zap.Error(err))
		} else if !response.IsEmpty() {
			m.signalSession.SendNewMessages(response)
		}
	}

	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		check()

		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				if m.isPaused() {
					continue
				}
				check()
			case <-m.quit:
				return
			}
		}
	}()
}

// watchIdentityImageChanges checks for identity images changes and publishes to the contact code when it happens
func (m *Messenger) watchIdentityImageChanges() {
	m.logger.Debug("watching identity image changes")
	if m.multiAccounts == nil {
		return
	}

	channel := m.multiAccounts.SubscribeToIdentityImageChanges()

	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		for {
			select {
			case change := <-channel:
				identityImages, err := m.multiAccounts.GetIdentityImages(m.account.KeyUID)
				if err != nil {
					m.logger.Error("failed to get profile pictures to save self contact", zap.Error(err))
					break
				}

				identityImagesMap := make(map[string]images.IdentityImage)
				for _, img := range identityImages {
					identityImagesMap[img.Name] = *img
				}
				m.selfContact.Images = identityImagesMap
				m.publishSelfContactSubscriptions(&SelfContactChangeEvent{ImagesChanged: true})

				if change.PublishExpected {
					err = m.syncProfilePictures(m.dispatchMessage, identityImages)
					if err != nil {
						m.logger.Error("failed to sync profile pictures to paired devices", zap.Error(err))
					}
					err = m.PublishIdentityImage()
					if err != nil {
						m.logger.Error("failed to publish identity image", zap.Error(err))
					}
				}
			case <-m.quit:
				return
			}
		}
	}()
}

func (m *Messenger) watchPendingCommunityRequestToJoin() {
	m.logger.Debug("watching community request to join")

	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		for {
			select {
			case <-time.After(time.Minute * 10):
				if m.isPaused() {
					continue
				}
				_, err := m.CheckAndDeletePendingRequestToJoinCommunity(context.Background(), false)
				if err != nil {
					m.logger.Error("failed to check and delete pending request to join community", zap.Error(err))
				}
			case <-m.quit:
				return
			}
		}
	}()
}

func (m *Messenger) PublishIdentityImage() error {
	// Reset last published time for ChatIdentity so new contact can receive data
	err := m.resetLastPublishedTimeForChatIdentity()
	if err != nil {
		m.logger.Error("failed to reset publish time", zap.Error(err))
		return err
	}

	// If not online, we schedule it
	if !m.Online() {
		m.shouldPublishContactCode = true
		return nil
	}

	return m.publishContactCode()
}

// handlePushNotificationClientRegistration handles registration events
func (m *Messenger) handlePushNotificationClientRegistrations(c chan struct{}) {
	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		for {
			select {
			case <-m.quit:
				return
			case _, more := <-c:
				if !more {
					return
				}
				if err := m.publishContactCode(); err != nil {
					m.logger.Error("failed to publish contact code", zap.Error(err))
				}
			}
		}
	}()
}

// Shutdown takes care of ensuring a clean shutdown of Messenger
func (m *Messenger) Shutdown() (err error) {
	if m == nil || !m.started {
		return nil
	}

	select {
	case _, ok := <-m.quit:
		if !ok {
			return errors.New("messenger already shutdown")
		}
	default:
	}

	// The settings loop may not have handled the last change yet.
	m.refreshProfileName()

	if !m.isPaused() {
		m.advanceHistoryCursors(m.historicSyncNow())
	}
	close(m.quit)
	m.cancel()
	m.curatedCommunitiesRefresh.shutdown()

	m.sender.Stop()

	m.shutdownWaitGroup.Wait()
	for i, task := range m.shutdownTasks {
		m.logger.Debug("running shutdown task", zap.Int("n", i))
		if tErr := task(); tErr != nil {
			m.logger.Info("shutdown task failed", zap.Error(tErr))
			if err == nil {
				// First error appeared.
				err = tErr
			} else {
				// We return all errors. They will be concatenated in the order of occurrence,
				// however, they will also be returned as a single error.
				err = errors.Wrap(err, tErr.Error())
			}
		}
	}
	m.started = false
	_ = m.logger.Sync()
	return
}

func (m *Messenger) initChatsFirstMessageTimestamp(communityCache map[string]*communities.Community, chats []*Chat) {
	communityChats, communityChatIDs := m.filterCommunityChats(chats)
	if len(communityChatIDs) == 0 {
		return
	}

	oldestMessageTimestamps, err := m.persistence.OldestMessageWhisperTimestampByChatIDs(communityChatIDs)
	if err != nil {
		m.logger.Warn("failed to get oldest message timestamps", zap.Error(err))
		return
	}

	changedCommunities := m.processCommunityChats(communityChats, communityCache, oldestMessageTimestamps)
	m.saveAndPublishCommunities(changedCommunities)
}

func (m *Messenger) filterCommunityChats(chats []*Chat) ([]*Chat, []string) {
	var communityChats []*Chat
	var communityChatIDs []string
	for _, chat := range chats {
		if chat.CommunityChat() && chat.FirstMessageTimestamp == FirstMessageTimestampUndefined {
			communityChats = append(communityChats, chat)
			communityChatIDs = append(communityChatIDs, chat.ID)
		}
	}
	return communityChats, communityChatIDs
}

func (m *Messenger) processCommunityChats(communityChats []*Chat, communityCache map[string]*communities.Community, oldestMessageTimestamps map[string]uint64) []*communities.Community {
	var changedCommunities []*communities.Community
	for _, chat := range communityChats {
		community := m.getCommunity(chat.CommunityID, communityCache)
		if community == nil {
			continue
		}

		oldestMessageTimestamp, ok := oldestMessageTimestamps[chat.ID]
		timestamp := uint32(FirstMessageTimestampNoMessage)
		if ok {
			if oldestMessageTimestamp == FirstMessageTimestampUndefined {
				continue
			}
			timestamp = whisperToUnixTimestamp(oldestMessageTimestamp)
		}

		changes, err := m.updateChatFirstMessageTimestampForCommunity(chat, timestamp, community)
		if err != nil {
			m.logger.Warn("failed to init first message timestamp", zap.Error(err), zap.String("chatID", chat.ID))
			continue
		}
		if changes != nil {
			changedCommunities = append(changedCommunities, community)
		}
	}
	return changedCommunities
}

func (m *Messenger) getCommunity(communityID string, communityCache map[string]*communities.Community) *communities.Community {
	community, ok := communityCache[communityID]
	if ok {
		return community
	}
	community, err := m.communitiesManager.GetByIDString(communityID)
	if err != nil {
		m.logger.Warn("failed to get community", zap.Error(err), zap.String("communityID", communityID))
		return nil
	}
	communityCache[communityID] = community
	return community
}

func (m *Messenger) saveAndPublishCommunities(communities []*communities.Community) {
	for _, community := range communities {
		err := m.communitiesManager.SaveAndPublish(community)
		if err != nil {
			m.logger.Warn("failed to save and publish community", zap.Error(err), zap.String("communityID", community.IDString()))
		}
	}
}

func (m *Messenger) addMessagesAndChat(chat *Chat, messages []*common.Message, response *MessengerResponse) (*MessengerResponse, error) {
	response.AddChat(chat)
	response.AddMessages(messages)
	err := m.persistence.SaveMessages(response.Messages())
	if err != nil {
		return nil, err
	}

	return response, m.saveChat(chat)
}

func (m *Messenger) reregisterForPushNotifications() error {
	m.logger.Info("contact state changed, re-registering for push notification")
	if m.pushNotificationClient == nil {
		return nil
	}

	return m.pushNotificationClient.Reregister(m.pushNotificationOptions())
}

func (m *Messenger) SetLocalPairing(localPairing bool) {
	m.localPairing = localPairing
}
func (m *Messenger) hasPairedDevices() bool {
	logger := m.logger.Named("hasPairedDevices")

	if m.localPairing {
		return true
	}

	var count int
	m.allInstallations.Range(func(installationID string, installation *types.Installation) (shouldContinue bool) {
		if installation.Enabled {
			count++
		}
		return true
	})
	logger.Debug("installations info",
		zap.Int("Number of installations", m.allInstallations.Len()),
		zap.Int("Number of enabled installations", count))
	return count > 1
}

func (m *Messenger) HasPairedDevices() bool {
	return m.hasPairedDevices()
}

// sendToPairedDevices will check if we have any paired devices and send to them if necessary
func (m *Messenger) sendToPairedDevices(ctx context.Context, spec common.RawMessage) error {
	hasPairedDevices := m.hasPairedDevices()
	// We send a message to any paired device
	if hasPairedDevices {
		_, err := m.sender.SendPrivate(ctx, &m.identity.PublicKey, &spec)
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Messenger) dispatchPairInstallationMessage(ctx context.Context, spec common.RawMessage) (common.RawMessage, error) {
	spec.ResendType = common.ResendTypeRawMessage
	spec.ResendMethod = common.ResendMethodSendPairInstallation
	spec.BeforeDispatch = func(message *common.RawMessage) error {
		message.BeforeDispatch = nil
		_, err := m.UpsertRawMessageToWatch(message)
		return err
	}

	_, err := m.sender.SendPairInstallation(ctx, &m.identity.PublicKey, &spec)
	return spec, err
}

func (m *Messenger) dispatchMessage(ctx context.Context, rawMessage common.RawMessage) (common.RawMessage, error) {
	if rawMessage.ContentTopic == "" {
		rawMessage.ContentTopic = rawMessage.LocalChatID
	}

	var err error
	var id []byte
	logger := m.logger.With(zap.String("site", "dispatchMessage"), zap.String("chatID", rawMessage.LocalChatID))
	chat, ok := m.allChats.Load(rawMessage.LocalChatID)
	if !ok {
		return rawMessage, errors.New("no chat found")
	}

	ctx, span := m.tracer.Start(ctx, "Messenger.dispatchMessage",
		oteltrace.WithAttributes(
			otelattribute.Int("chatType", int(chat.ChatType)),
		),
	)
	defer span.End()

	switch chat.ChatType {
	case ChatTypeOneToOne:
		publicKey, err := chat.PublicKey()
		if err != nil {
			return rawMessage, err
		}

		if publicKey.Curve != m.identity.PublicKey.Curve {
			return rawMessage, errors.New("public key curve does not match")
		}

		if crypto.IsPubKeyEqual(publicKey, &m.identity.PublicKey) && !rawMessage.SkipEncryptionLayer {
			rawMessage.TrackSelfDelivery = rawMessage.MessageType == protobuf.ApplicationMetadataMessage_CHAT_MESSAGE ||
				rawMessage.MessageType == protobuf.ApplicationMetadataMessage_EDIT_MESSAGE
			rawMessage.SendPushNotification = false
			if m.hasPairedDevices() {
				id, err = m.sender.SendPrivate(ctx, publicKey, &rawMessage)
			} else {
				// Use the normal private message ID and persistence hook with no recipients.
				rawMessage.Sent = true
				id, err = m.sender.SendGroup(ctx, nil, &rawMessage)
			}
			if err != nil {
				return rawMessage, err
			}
			break
		}

		//SendPrivate will alter message identity and possibly datasyncid, so we save an unchanged
		//message for sending to paired devices later
		specCopyForPairedDevices := rawMessage
		id, err = m.sender.SendPrivate(ctx, publicKey, &rawMessage)
		if err != nil {
			return rawMessage, err
		}

		err = m.sendToPairedDevices(ctx, specCopyForPairedDevices)

		if err != nil {
			return rawMessage, err
		}

	case ChatTypePublic, ChatTypeProfile:
		logger.Debug("sending public message", zap.String("chatName", chat.Name))
		id, err = m.sender.SendPublic(ctx, rawMessage.ContentTopic, rawMessage)
		if err != nil {
			return rawMessage, err
		}

	case ChatTypeCommunityChat:
		community, err := m.communitiesManager.GetByIDString(chat.CommunityID)
		if err != nil {
			return rawMessage, err
		}
		// Use a single content-topic for all community chats.
		// Reasoning: https://github.com/status-im/status-go/pull/5864
		rawMessage.ContentTopic = community.UniversalChatID()
		rawMessage.PubsubTopic = community.PubsubTopic()

		canPost, err := m.communitiesManager.CanPost(&m.identity.PublicKey, chat.CommunityID, chat.CommunityChatID(), rawMessage.MessageType)
		if err != nil {
			return rawMessage, err
		}

		if !canPost {
			m.logger.Error("can't post on chat",
				zap.String("chatID", chat.ID),
				zap.String("chatName", chat.Name),
				zap.Any("messageType", rawMessage.MessageType),
			)
			return rawMessage, fmt.Errorf("can't post message type '%d' on chat '%s'", rawMessage.MessageType, logutils.TruncateWithDot(chat.ID))
		}

		logger.Debug("sending community chat message", zap.String("chatName", chat.Name))
		rawMessage.CommunityID, err = cryptotypes.DecodeHex(chat.CommunityID)
		if err != nil {
			return rawMessage, err
		}
		isCommunityEncrypted, err := m.communitiesManager.IsEncrypted(chat.CommunityID)
		if err != nil {
			return rawMessage, err
		}
		isChannelEncrypted, err := m.communitiesManager.IsChannelEncrypted(chat.CommunityID, chat.ID)
		if err != nil {
			return rawMessage, err
		}
		isEncrypted := isCommunityEncrypted || isChannelEncrypted
		if !isEncrypted {
			id, err = m.sender.SendPublic(ctx, rawMessage.ContentTopic, rawMessage)
			if err != nil {
				return rawMessage, err
			}
		} else {
			if isChannelEncrypted {
				rawMessage.HashRatchetGroupID = []byte(chat.ID)
			} else {
				rawMessage.HashRatchetGroupID = rawMessage.CommunityID
			}

			id, err = m.sender.SendCommunity(ctx, &rawMessage)
			if err != nil {
				return rawMessage, err
			}
		}
	case ChatTypePrivateGroupChat:
		logger.Debug("sending group message", zap.String("chatName", chat.Name))
		if rawMessage.Recipients == nil {
			rawMessage.Recipients, err = chat.MembersAsPublicKeys()
			if err != nil {
				return rawMessage, err
			}
		}

		hasPairedDevices := m.hasPairedDevices()

		if !hasPairedDevices {

			// Filter out my key from the recipients
			n := 0
			for _, recipient := range rawMessage.Recipients {
				if !crypto.IsPubKeyEqual(recipient, &m.identity.PublicKey) {
					rawMessage.Recipients[n] = recipient
					n++
				}
			}
			rawMessage.Recipients = rawMessage.Recipients[:n]
		}

		// We won't really send the message out if there's no recipients
		if len(rawMessage.Recipients) == 0 {
			rawMessage.Sent = true
		}

		// We skip wrapping in some cases (emoji reactions for example)
		if !rawMessage.SkipGroupMessageWrap {
			rawMessage.MessageType = protobuf.ApplicationMetadataMessage_MEMBERSHIP_UPDATE_MESSAGE
		}

		id, err = m.sender.SendGroup(ctx, rawMessage.Recipients, &rawMessage)
		if err != nil {
			return rawMessage, err
		}

	default:
		return rawMessage, errors.New("chat type not supported")
	}
	rawMessage.ID = cryptotypes.EncodeHex(id)
	rawMessage.SendCount++
	rawMessage.LastSent = m.getTimesource().GetCurrentTime()
	err = m.persistence.SaveRawMessage(&rawMessage)
	if err != nil {
		return rawMessage, err
	}

	if m.dispatchMessageTestCallback != nil {
		m.dispatchMessageTestCallback(rawMessage)
	}
	return rawMessage, nil
}

// SendChatMessage takes a minimal message and sends it based on the corresponding chat
func (m *Messenger) SendChatMessage(ctx context.Context, message *common.Message) (*MessengerResponse, error) {
	message.StartsThread = false
	return m.sendChatMessage(ctx, message)
}

// SendChatMessages takes a array of messages and sends it based on the corresponding chats
func (m *Messenger) SendChatMessages(ctx context.Context, messages []*common.Message) (*MessengerResponse, error) {
	var response MessengerResponse

	generatedAlbumID, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}

	imagesCount := uint32(0)
	for _, message := range messages {
		if message.ContentType == protobuf.ChatMessage_IMAGE {
			imagesCount++
		}

	}

	for _, message := range messages {
		if message.ContentType == protobuf.ChatMessage_IMAGE && len(messages) > 1 {
			err = message.SetAlbumIDAndImagesCount(generatedAlbumID.String(), imagesCount)
			if err != nil {
				return nil, err
			}
		}
		messageResponse, err := m.SendChatMessage(ctx, message)
		if err != nil {
			return nil, err
		}
		err = response.Merge(messageResponse)
		if err != nil {
			return nil, err
		}
	}

	return &response, nil
}

// sendChatMessage takes a minimal message and sends it based on the corresponding chat
func (m *Messenger) sendChatMessage(ctx context.Context, message *common.Message) (*MessengerResponse, error) {
	chat, ok := m.allChats.Load(message.ChatId)
	if !ok {
		return nil, ErrChatNotFoundError
	}

	if message.ResponseTo != "" {
		target, err := m.persistence.replyTarget(chat.ID, message.ResponseTo)
		if err != nil {
			return nil, err
		}
		if target == nil {
			return nil, ErrInvalidResponseTo
		}
	}

	displayName, err := m.settings.DisplayName()
	if err != nil {
		return nil, err
	}

	message.DisplayName = displayName

	ensName, err := m.settings.ENSName()
	if err != nil {
		m.logger.Warn("failed to read ENS name", zap.Error(err))
	} else if strings.HasSuffix(ensName, ".eth") {
		message.EnsName = ensName
	}

	ctx, span := m.tracer.Start(ctx, "Messenger.sendChatMessage",
		oteltrace.WithAttributes(
			otelattribute.Stringer("messageType", message.MessageType),
			otelattribute.Stringer("contentType", message.ContentType),
			otelattribute.String("from", message.From),
			otelattribute.String("displayName", message.DisplayName),
			otelattribute.String("chatId", message.ChatId),
			otelattribute.String("clock", strconv.FormatUint(message.Clock, 10)),
			otelattribute.String("timestamp", strconv.FormatUint(message.Timestamp, 10)),
		),
	)
	defer span.End()

	replacedText, err := m.mentionsManager.ReplaceWithPublicKey(message.ChatId, message.Text)
	if err == nil {
		message.Text = replacedText
	} else {
		m.logger.Error("failed to replace text with public key", zap.String("chatID", logutils.TruncateWithDot(message.ChatId)), zap.Error(err))
	}

	if len(message.ImagePath) != 0 {

		err := message.LoadImage()
		if err != nil {
			return nil, err
		}

	} else if len(message.CommunityID) != 0 {
		community, err := m.communitiesManager.GetByIDString(message.CommunityID)
		if err != nil {
			return nil, err
		}

		wrappedCommunity, err := community.ToProtocolMessageBytes()
		if err != nil {
			return nil, err
		}

		message.Payload = &protobuf.ChatMessage_Community{Community: wrappedCommunity}

		message.ContentType = protobuf.ChatMessage_COMMUNITY
	} else if len(message.AudioPath) != 0 {
		err := message.LoadAudio()
		if err != nil {
			return nil, err
		}
	}

	// We consider link previews non-critical data, so we do not want to block
	// messages from being sent.

	unfurledLinks, err := message.ConvertLinkPreviewsToProto()
	if err != nil {
		m.logger.Error("failed to convert link previews", zap.Error(err))
	} else {
		message.UnfurledLinks = unfurledLinks
	}

	unfurledStatusLinks, err := message.ConvertStatusLinkPreviewsToProto()
	if err != nil {
		m.logger.Error("failed to convert status link previews", zap.Error(err))
	} else {
		message.UnfurledStatusLinks = unfurledStatusLinks
	}

	var response MessengerResponse

	if !m.featureFlags.Threads {
		message.ThreadId = nil
	} else if message.GetThreadId() != "" {
		if !chat.SupportsThreads() {
			return nil, ErrThreadsNotSupportedForChatType
		}

		message.ThreadMetadataCreationAuthorized = true
		thread, err := m.persistence.ThreadByID(chat.ID, message.GetThreadId())
		switch {
		case err == nil:
			if thread.Deleted {
				return nil, ErrThreadDeleted
			}
			// A synced or restored follow choice may be ahead of the chat clock.
			if chat.LastClockValue < thread.FollowedClock {
				chat.LastClockValue = thread.FollowedClock
			}
			message.ThreadMetadataCreationAuthorized = false
		case errors.Is(err, common.ErrRecordNotFound):
			parentMessage, parentErr := m.persistence.MessageByID(message.GetThreadId())
			if parentErr != nil && !errors.Is(parentErr, common.ErrRecordNotFound) {
				return nil, parentErr
			}
			if parentErr == nil && parentMessage.LocalChatID == chat.ID && parentMessage.Deleted {
				return nil, ErrThreadDeleted
			}
			allowed, permissionErr := m.senderCanCreateThread(chat, &m.identity.PublicKey)
			if permissionErr != nil {
				return nil, permissionErr
			}
			if !allowed {
				return nil, errors.New(communityMemberOnlyThreadCreationError)
			}
		default:
			return nil, err
		}
	}

	err = m.handleStandaloneChatIdentity(chat)
	if err != nil {
		return nil, err
	}

	err = extendMessageFromChat(message, chat, &m.identity.PublicKey, m.getTimesource())
	if err != nil {
		return nil, err
	}

	err = m.addContactRequestPropagatedState(message)
	if err != nil {
		return nil, err
	}

	encodedMessage, err := m.encodeChatEntity(chat, message)
	if err != nil {
		return nil, err
	}

	rawMessage := common.RawMessage{
		LocalChatID:          chat.ID,
		SendPushNotification: m.featureFlags.PushNotifications,
		Payload:              encodedMessage,
		MessageType:          protobuf.ApplicationMetadataMessage_CHAT_MESSAGE,
		ResendType:           chat.DefaultResendType(),
	}

	if message.ThreadMetadataCreationAuthorized && message.GetThreadId() != "" {
		name := m.persistence.threadNameFromParentByID(message.GetThreadId())
		if err := m.persistence.UpsertThread(message.GetThreadId(), chat.ID, message.GetThreadId(), name); err != nil {
			return nil, err
		}
		if err := m.persistence.SetThreadCreator(message.GetThreadId(), chat.ID, contacts.ContactIDFromPublicKey(&m.identity.PublicKey)); err != nil {
			return nil, err
		}
		if err := m.dispatchThreadCreationMetadata(ctx, chat, message.GetThreadId(), name); err != nil {
			return nil, err
		}
	}

	// We want to save the raw message before dispatching it, to avoid race conditions
	// since it might get dispatched and confirmed before it's saved.
	// This is not the best solution, probably it would be better to split
	// the sent status in a different table and join on query for messages,
	// but that's a much larger change and it would require an expensive migration of clients
	rawMessage.BeforeDispatch = func(rawMessage *common.RawMessage) error {

		if rawMessage.Sent {
			message.OutgoingStatus = common.OutgoingStatusSent
		}
		message.ID = rawMessage.ID
		err = message.PrepareContent(crypto.PubkeyToHex(&m.identity.PublicKey))
		if err != nil {
			return err
		}

		span.SetAttributes(
			otelattribute.String("ID", message.ID),
		)

		err = chat.UpdateFromMessage(message, m.getTimesource())
		if err != nil {
			return err
		}
		chat.RecordOwnSend(message)

		err := m.persistence.SaveMessages([]*common.Message{message})
		if err != nil {
			return err
		}

		// ensure that the message is saved only once
		rawMessage.BeforeDispatch = nil

		return nil
	}

	rawMessage, err = m.dispatchMessage(ctx, rawMessage)
	if err != nil {
		return nil, err
	}
	m.touchThreadActivity([]*common.Message{message}, func(*common.Message) bool { return true })
	if err := m.updateThreadFollowsFromMessages([]*common.Message{message}, &response); err != nil {
		return nil, err
	}
	msg, err := m.pullMessagesAndResponsesFromDB([]*common.Message{message})
	if err != nil {
		return nil, err
	}

	if err := m.updateChatFirstMessageTimestamp(chat, whisperToUnixTimestamp(message.WhisperTimestamp), &response); err != nil {
		return nil, err
	}

	response.SetMessages(msg)
	err = m.addThreadsToResponse(&response, msg)
	if err != nil {
		return nil, err
	}
	response.AddChat(chat)

	m.logger.Debug("inside sendChatMessage",
		zap.String("id", message.ID),
		zap.String("from", message.From),
		zap.String("displayName", message.DisplayName),
		zap.String("ChatId", message.ChatId),
		zap.String("Clock", strconv.FormatUint(message.Clock, 10)),
		zap.String("Timestamp", strconv.FormatUint(message.Timestamp, 10)),
	)
	err = m.prepareMessages(response.messages)

	if err != nil {
		return nil, err
	}

	// Push outgoing message to local-notifications so clients (e.g. Android) receive it
	// via the same signal path as incoming messages and can refresh the notification.
	if allowed, _ := m.settings.GetAllowNotifications(); allowed {
		var community *communities.Community
		if chat.CommunityChat() && chat.CommunityID != "" {
			community, _ = m.communitiesManager.GetByIDString(chat.CommunityID)
		}
		authorID := crypto.PubkeyToHex(&m.identity.PublicKey)
		authorName, _ := m.settings.DisplayName()
		var authorIcon string
		if img, err := m.multiAccounts.GetIdentityImage(m.account.KeyUID, images.SmallDimName); err == nil && img != nil && len(img.Payload) > 0 {
			authorIcon, _ = images.GetPayloadDataURI(img.Payload)
		}
		if authorIcon == "" {
			authorIcon, _ = identicon.GenerateBase64(authorID)
		}
		outgoingNotif := NewOutgoingMessageNotification(message.ID, message, chat, community, authorName, authorIcon, authorID)
		if threadID := message.GetThreadId(); threadID != "" {
			threadName := ""
			if thread, err := m.persistence.ThreadByID(chat.ID, threadID); err == nil {
				threadName = thread.Name
			} else if !errors.Is(err, common.ErrRecordNotFound) {
				return nil, err
			}
			messagePreview := messagePreviewNameAndMessage
			if preview, err := m.settings.GetMessagePreview(); err == nil {
				messagePreview = preview
			}
			setThreadNotificationMetadata(outgoingNotif, chat, message, threadName, messagePreview)
		}
		localnotifications.PushMessages(m.signalSession, []*localnotifications.Notification{outgoingNotif})
	}

	return &response, m.saveChat(chat)
}

func whisperToUnixTimestamp(whisperTimestamp uint64) uint32 {
	return uint32(whisperTimestamp / 1000)
}

func (m *Messenger) updateChatFirstMessageTimestamp(chat *Chat, timestamp uint32, response *MessengerResponse) error {
	// Currently supported only for communities
	if !chat.CommunityChat() {
		return nil
	}

	community, err := m.communitiesManager.GetByIDStringReadonly(chat.CommunityID)
	if err != nil {
		return err
	}

	if community.IsControlNode() && chat.UpdateFirstMessageTimestamp(timestamp) {
		community, changes, err := m.communitiesManager.EditChatFirstMessageTimestamp(community.ID(), chat.ID, chat.FirstMessageTimestamp)
		if err != nil {
			return err
		}

		response.AddCommunity(community)
		response.CommunityChanges = append(response.CommunityChanges, changes)
	}

	return nil
}

func (m *Messenger) updateChatFirstMessageTimestampForCommunity(chat *Chat, timestamp uint32, community *communities.Community) (*communities.CommunityChanges, error) {
	if community.IsControlNode() && chat.UpdateFirstMessageTimestamp(timestamp) {
		return m.communitiesManager.UpdateChatFirstMessageTimestamp(community, chat.ID, chat.FirstMessageTimestamp)
	}
	return nil, nil
}

func (m *Messenger) ShareImageMessage(request *requests.ShareImageMessage) (*MessengerResponse, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	response := &MessengerResponse{}

	msg, err := m.persistence.MessageByID(request.MessageID)
	if err != nil {
		return nil, err
	}

	var messages []*common.Message
	for _, pk := range request.Users {
		message := common.NewMessage()
		message.ChatId = pk.String()
		message.Payload = msg.Payload
		message.Text = "This message has been shared with you"
		message.ContentType = protobuf.ChatMessage_IMAGE
		messages = append(messages, message)

		r, err := m.CreateOneToOneChat(&requests.CreateOneToOneChat{ID: pk})
		if err != nil {
			return nil, err
		}

		if err := response.Merge(r); err != nil {
			return nil, err
		}
	}

	sendMessagesResponse, err := m.SendChatMessages(context.Background(), messages)
	if err != nil {
		return nil, err
	}

	if err := response.Merge(sendMessagesResponse); err != nil {
		return nil, err
	}

	return response, nil
}

func (m *Messenger) InstallationID() string {
	return m.installationID
}

func (m *Messenger) KeyUID() string {
	return m.account.KeyUID
}

// syncChat sync a chat with paired devices
func (m *Messenger) syncChat(ctx context.Context, chatToSync *Chat, rawMessageHandler RawMessageHandler) error {
	var err error
	if !m.hasPairedDevices() {
		return nil
	}
	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncChat{
		Clock:    clock,
		Id:       chatToSync.ID,
		Name:     chatToSync.Name,
		ChatType: uint32(chatToSync.ChatType),
		Active:   chatToSync.Active,
	}
	chatMuteTill, _ := time.Parse(time.RFC3339, chatToSync.MuteTill.Format(time.RFC3339))
	if chatToSync.Muted && chatMuteTill.Equal(time.Time{}) {
		// Only set Muted if it is "permanently" muted
		syncMessage.Muted = true
	}
	if chatToSync.OneToOne() {
		syncMessage.Name = "" // The Name is useless in 1-1 chats
	}
	if chatToSync.PrivateGroupChat() {
		syncMessage.MembershipUpdateEvents = make([]*protobuf.MembershipUpdateEvents, len(chatToSync.MembershipUpdates))
		for i, membershipUpdate := range chatToSync.MembershipUpdates {
			syncMessage.MembershipUpdateEvents[i] = &protobuf.MembershipUpdateEvents{
				Clock:      membershipUpdate.ClockValue,
				Type:       uint32(membershipUpdate.Type),
				Members:    membershipUpdate.Members,
				Name:       membershipUpdate.Name,
				Signature:  membershipUpdate.Signature,
				ChatId:     membershipUpdate.ChatID,
				From:       membershipUpdate.From,
				RawPayload: membershipUpdate.RawPayload,
				Color:      membershipUpdate.Color,
				Image:      membershipUpdate.Image,
			}
		}
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_CHAT,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) syncClearHistory(ctx context.Context, publicChat *Chat, rawMessageHandler RawMessageHandler) error {
	var err error
	if !m.hasPairedDevices() {
		return nil
	}
	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncClearHistory{
		ChatId:    publicChat.ID,
		ClearedAt: publicChat.DeletedAtClockValue,
	}

	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_CLEAR_HISTORY,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) syncChatRemoving(ctx context.Context, id string, rawMessageHandler RawMessageHandler) error {
	var err error
	if !m.hasPairedDevices() {
		return nil
	}
	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncChatRemoved{
		Clock: clock,
		Id:    id,
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_CHAT_REMOVED,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

// syncContact sync as contact with paired devices
func (m *Messenger) syncContact(ctx context.Context, contact *contacts.Contact, rawMessageHandler RawMessageHandler) error {
	var err error
	if contact.IsSyncing {
		return nil
	}
	if !m.hasPairedDevices() {
		return nil
	}
	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage := m.buildSyncContactMessage(contact)

	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_INSTALLATION_CONTACT_V2,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) propagateSyncInstallationCommunityWithHRKeys(msg *protobuf.SyncInstallationCommunity, c *communities.Community) error {
	communityKeys, err := m.messaging.GetAllHRKeysMarshaledV1(c.ID())
	if err != nil {
		return err
	}
	msg.EncryptionKeysV1 = communityKeys

	communityAndChannelKeys := [][]byte{}
	communityKeys, err = m.messaging.GetAllHRKeysMarshaledV2(c.ID())
	if err != nil {
		return err
	}
	if len(communityKeys) > 0 {
		communityAndChannelKeys = append(communityAndChannelKeys, communityKeys)
	}

	for channelID := range c.Chats() {
		channelKeys, err := m.messaging.GetAllHRKeysMarshaledV2([]byte(c.IDString() + channelID))
		if err != nil {
			return err
		}
		if len(channelKeys) > 0 {
			communityAndChannelKeys = append(communityAndChannelKeys, channelKeys)
		}
	}
	msg.EncryptionKeysV2 = communityAndChannelKeys

	return nil
}

func (m *Messenger) buildSyncInstallationCommunity(community *communities.Community, clock uint64) (*protobuf.SyncInstallationCommunity, error) {
	communitySettings, err := m.communitiesManager.GetCommunitySettingsByID(community.ID())
	if err != nil {
		return nil, err
	}

	syncControlNode, err := m.communitiesManager.GetSyncControlNode(community.ID())
	if err != nil {
		return nil, err
	}

	syncMessage, err := community.ToSyncInstallationCommunityProtobuf(clock, communitySettings, syncControlNode)
	if err != nil {
		return nil, err
	}

	err = m.propagateSyncInstallationCommunityWithHRKeys(syncMessage, community)
	if err != nil {
		return nil, err
	}

	return syncMessage, nil
}

func (m *Messenger) syncCommunity(ctx context.Context, community *communities.Community, rawMessageHandler RawMessageHandler) error {
	logger := m.logger.Named("syncCommunity")
	if !m.hasPairedDevices() {
		logger.Debug("device has no paired devices")
		return nil
	}

	logger.Debug("device has paired device(s)")

	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage, err := m.buildSyncInstallationCommunity(community, clock)
	if err != nil {
		return err
	}

	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_INSTALLATION_COMMUNITY,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}
	logger.Debug("message dispatched")

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) SyncBookmark(ctx context.Context, bookmark *browsers.Bookmark, rawMessageHandler RawMessageHandler) error {
	if !m.hasPairedDevices() {
		return nil
	}

	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncBookmark{
		Clock:     clock,
		Url:       bookmark.URL,
		Name:      bookmark.Name,
		ImageUrl:  bookmark.ImageURL,
		Removed:   bookmark.Removed,
		DeletedAt: bookmark.DeletedAt,
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_BOOKMARK,
		ResendType:  common.ResendTypeDataSync,
	}
	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) SyncEnsNamesWithDispatchMessage(ctx context.Context, usernameDetail *ensservice.UsernameDetail) error {
	return m.syncEnsUsernameDetail(ctx, usernameDetail, m.dispatchMessage)
}

func (m *Messenger) syncEnsUsernameDetails(ctx context.Context, rawMessageHandler RawMessageHandler) error {
	if !m.hasPairedDevices() {
		return nil
	}

	ensNameDetails, err := m.getEnsUsernameDetails()
	if err != nil {
		return err
	}
	for _, d := range ensNameDetails {
		if err = m.syncEnsUsernameDetail(ctx, d, rawMessageHandler); err != nil {
			return err
		}
	}
	return nil
}

func (m *Messenger) saveEnsUsernameDetailProto(syncMessage *protobuf.SyncEnsUsernameDetail) (*ensservice.UsernameDetail, error) {
	ud := &ensservice.UsernameDetail{
		Username: syncMessage.Username,
		Clock:    syncMessage.Clock,
		ChainID:  syncMessage.ChainId,
		Removed:  syncMessage.Removed,
	}
	db := ensservice.NewEnsDatabase(m.database)
	err := db.SaveOrUpdateEnsUsername(ud)
	if err != nil {
		return nil, err
	}
	return ud, nil
}

func (m *Messenger) HandleSyncEnsUsernameDetail(ctx context.Context, state *ReceivedMessageState, syncMessage *protobuf.SyncEnsUsernameDetail, statusMessage *common.StatusMessage) error {
	ud, err := m.saveEnsUsernameDetailProto(syncMessage)
	if err != nil {
		return err
	}
	state.Response.AddEnsUsernameDetail(ud)
	return nil
}

func (m *Messenger) syncEnsUsernameDetail(ctx context.Context, usernameDetail *ensservice.UsernameDetail, rawMessageHandler RawMessageHandler) error {
	syncMessage := &protobuf.SyncEnsUsernameDetail{
		Clock:    usernameDetail.Clock,
		Username: usernameDetail.Username,
		ChainId:  usernameDetail.ChainID,
		Removed:  usernameDetail.Removed,
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	_, chat := m.getLastClockWithRelatedChat()
	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_ENS_USERNAME_DETAIL,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	return err
}

func (m *Messenger) syncAccountCustomizationColor(ctx context.Context, acc *multiaccounts.Account) error {
	if !m.hasPairedDevices() {
		return nil
	}

	_, chat := m.getLastClockWithRelatedChat()

	message := &protobuf.SyncAccountCustomizationColor{
		KeyUid:             acc.KeyUID,
		CustomizationColor: string(acc.CustomizationColor),
		UpdatedAt:          acc.CustomizationColorClock,
	}

	encodedMessage, err := proto.Marshal(message)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_ACCOUNT_CUSTOMIZATION_COLOR,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = m.dispatchMessage(ctx, rawMessage)
	return err
}

func (m *Messenger) SyncTrustedUser(ctx context.Context, publicKey string, ts verification.TrustStatus, rawMessageHandler RawMessageHandler) error {
	if !m.hasPairedDevices() {
		return nil
	}

	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncTrustedUser{
		Clock:  clock,
		Id:     publicKey,
		Status: protobuf.SyncTrustedUser_TrustStatus(ts),
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_TRUSTED_USER,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) SyncVerificationRequest(ctx context.Context, vr *verification.Request, rawMessageHandler RawMessageHandler) error {
	if !m.hasPairedDevices() {
		return nil
	}

	clock, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncVerificationRequest{
		Id:                 vr.ID,
		Clock:              clock,
		From:               vr.From,
		To:                 vr.To,
		Challenge:          vr.Challenge,
		Response:           vr.Response,
		RequestedAt:        vr.RequestedAt,
		RepliedAt:          vr.RepliedAt,
		VerificationStatus: protobuf.SyncVerificationRequest_VerificationStatus(vr.RequestStatus),
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_VERIFICATION_REQUEST,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	if err != nil {
		return err
	}

	chat.LastClockValue = clock
	return m.saveChat(chat)
}

// RetrieveAll retrieves messages from all filters, processes them and returns a
// MessengerResponse to the client
func (m *Messenger) RetrieveAll() (*MessengerResponse, error) {
	chatWithMessages, restore, err := m.messaging.RetrieveRawBatch()
	if err != nil {
		return nil, err
	}

	response, err := m.handleRetrievedMessages(chatWithMessages, true, false)
	if err != nil {
		restore()
		return nil, err
	}
	return response, nil
}

func (m *Messenger) StartRetrieveMessagesLoop(_ time.Duration, cancel <-chan struct{}) {
	m.shutdownWaitGroup.Add(2)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()

		matchedCh := m.messaging.SubscribeFilterMatched()
		defer m.messaging.UnsubscribeFilterMatched(matchedCh)

		runRetrieveMessagesLoop(matchedCh, cancel, m.quit, m.ProcessAllMessages)
	}()

	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()

		runSDSValidationRetryLoop(m.sdsValidationRetryTrigger, cancel, m.quit,
			m.hasSDSValidationRetries, m.processSDSValidationRetries)
	}()
}

func (m *Messenger) ProcessAllMessages() {
	response, err := m.RetrieveAll()
	if err != nil {
		m.logger.Error("failed to retrieve raw messages", zap.Error(err))
		return
	}
	m.PublishMessengerResponse(response)
}

func (m *Messenger) PublishMessengerResponse(response *MessengerResponse) {
	if response.IsEmpty() {
		return
	}

	notifications := response.Notifications()
	// Clear notifications as not used for now
	response.ClearNotifications()
	m.signalSession.SendNewMessages(response)
	localnotifications.PushMessages(m.signalSession, notifications)
}

// contactRequestNotificationPreview returns whether a contact-request-type local
// notification should be shown (based on AllowNotifications and ContactRequests settings)
// and the applicable message preview mode. Used for group invites and community join requests.
func (m *Messenger) contactRequestNotificationPreview() (show bool, preview int) {
	if allow, _ := m.settings.GetAllowNotifications(); !allow {
		return false, 0
	}
	if v, _ := m.settings.GetContactRequests(); v == notifValueTurnOff {
		return false, 0
	}
	preview = messagePreviewNameAndMessage
	if v, err := m.settings.GetMessagePreview(); err == nil {
		preview = v
	}
	return true, preview
}

type CurrentMessageState struct {
	// Message is the protobuf message received
	Message *protobuf.ChatMessage
	// MessageID is the ID of the message
	MessageID string
	// WhisperTimestamp is the whisper timestamp of the message
	WhisperTimestamp uint64
	// Contact is the contact associated with the author of the message
	Contact *contacts.Contact
	// PublicKey is the public key of the author of the message
	PublicKey   *ecdsa.PublicKey
	FromArchive bool

	StatusMessage *common.StatusMessage
}

type ReceivedMessageState struct {
	// State on the message being processed
	CurrentMessageState *CurrentMessageState
	// AllChats in memory
	AllChats *chatMap
	// All contacts in memory
	AllContacts *contactMap
	// List of contacts modified
	ModifiedContacts *stringBoolMap
	// All installations in memory
	AllInstallations      *installationMap
	ModifiedInstallations *stringBoolMap
	// List of installations targeted to this device modified
	TargetedInstallations *stringBoolMap
	// Map of existing messages
	ExistingMessagesMap map[string]bool
	// SDS messages whose application handlers succeeded in this receive batch.
	processedSDSMessages map[string]bool
	// EmojiReactions is a list of emoji reactions for the current batch
	// indexed by from-message-id-emoji-type
	EmojiReactions map[string]*EmojiReaction
	// GroupChatInvitations is a list of invitation requests or rejections
	GroupChatInvitations map[string]*GroupChatInvitation
	// Response to the client
	Response           *MessengerResponse
	ResolvePrimaryName func(string) (string, error)
	// CommunityLookup fetches community by ID for notification icons (nil safe)
	CommunityLookup func(communityID string) *communities.Community
	// Timesource is a time source for clock values/timestamps.
	Timesource              common.TimeSource
	AllBookmarks            map[string]*browsers.Bookmark
	AllVerificationRequests []*verification.Request
	AllTrustStatus          map[string]verification.TrustStatus
	// processedCommunityChanges counts the Response.CommunityChanges already
	// handled by processCommunityChanges
	processedCommunityChanges int
	// replaying is set while applying data transferred by pairing. That data
	// was already announced by the device it came from, so nothing is sent.
	replaying bool
}

// addNewMessageNotification takes a common.Message and generates a new NotificationBody and appends it to the
// []Response.Notifications if the message is m.New
func (r *ReceivedMessageState) addNewMessageNotification(messenger *Messenger, settings NotificationSettingsProvider, publicKey ecdsa.PublicKey, msg *common.Message, responseTo *common.Message, profilePicturesVisibility int) error {
	if !msg.New {
		return nil
	}

	pubKey, err := msg.GetSenderPubKey()
	if err != nil {
		return err
	}
	contactID := contacts.ContactIDFromPublicKey(pubKey)

	chat, ok := r.AllChats.Load(msg.LocalChatID)
	if !ok {
		return fmt.Errorf("chat ID '%s' not present", logutils.TruncateWithDot(msg.LocalChatID))
	}

	contact, ok := r.AllContacts.Load(contactID)
	if !ok {
		return fmt.Errorf("contact ID '%s' not present", logutils.TruncateWithDot(contactID))
	}

	// Use contact from persistence when available so we get Images with Payload (needed for notification icon
	// data URIs). In-memory contacts may have had Payload cleared by updateContactImagesURL for memory.
	if messenger != nil && messenger.persistence != nil {
		if dbContact, err := messenger.persistence.ContactByID(contactID); err == nil && dbContact != nil && len(dbContact.Images) > 0 {
			contact = dbContact
		}
	}

	threadMuted, err := messenger.isThreadMuted(msg.LocalChatID, msg.GetThreadId())
	if err != nil {
		return err
	}
	isMentionOrReply := msg.Mentioned || (responseTo != nil && responseTo.From == crypto.PubkeyToHex(&publicKey))
	if !chat.Muted && (!threadMuted || isMentionOrReply) {
		if showMessageNotification(settings, publicKey, msg, chat, responseTo) {
			messagePreview := messagePreviewNameAndMessage
			if settings != nil {
				if v, err := settings.GetMessagePreview(); err == nil {
					messagePreview = v
				}
			}
			var community *communities.Community
			if chat.CommunityChat() && r.CommunityLookup != nil {
				community = r.CommunityLookup(chat.CommunityID)
			}
			notification, err := NewMessageNotification(msg.ID, msg, chat, contact, community, r.ResolvePrimaryName, profilePicturesVisibility, messagePreview)
			if err != nil {
				return err
			}
			if threadID := msg.GetThreadId(); threadID != "" {
				threadName := ""
				if thread, err := messenger.persistence.ThreadByID(chat.ID, threadID); err == nil {
					threadName = thread.Name
				} else if !errors.Is(err, common.ErrRecordNotFound) {
					return err
				}
				setThreadNotificationMetadata(notification, chat, msg, threadName, messagePreview)
			}
			r.Response.AddNotification(notification)
		}
	}

	return nil
}

// updateExistingActivityCenterNotification updates AC notification if it exists and hasn't been read yet
func (r *ReceivedMessageState) updateExistingActivityCenterNotification(publicKey ecdsa.PublicKey, m *Messenger, message *common.Message, responseTo *common.Message) error {
	notification, err := m.persistence.GetActivityCenterNotificationByID(cryptotypes.FromHex(message.ID))
	if err != nil {
		return err
	}

	if notification == nil || notification.Read {
		return nil
	}

	notification.Message = message
	// A thread start notification points to the thread's parent rather than to
	// the message's reply target, so keep that parent across edits.
	keepThreadParent := message.GetThreadId() != "" && notification.Type == ActivityCenterNotificationTypeReply &&
		notification.ReplyMessage != nil && notification.ReplyMessage.ID != message.ResponseTo
	if !keepThreadParent {
		notification.ReplyMessage = responseTo
	}
	notification.UpdatedAt = m.GetCurrentTimeInMillis()

	err = m.addActivityCenterNotification(r.Response, notification, nil)
	if err != nil {
		return err
	}

	return nil
}

// function returns if the community is joined before the clock
func (m *Messenger) isCommunityJoinedBeforeClock(publicKey ecdsa.PublicKey, communityID string, clock uint64) (bool, error) {
	community, err := m.communitiesManager.GetByIDString(communityID)
	if err != nil {
		return false, err
	}

	if !community.Joined() || clock < uint64(community.JoinedAt()) {
		joinedClock, err := m.communitiesManager.GetCommunityRequestToJoinClock(&publicKey, communityID)
		if err != nil {
			return false, err
		}

		// no request to join, or request to join is after the message
		if joinedClock == 0 || clock < joinedClock {
			return false, nil
		}
		return true, nil
	}
	return true, nil
}

// addNewActivityCenterNotification takes a common.Message and generates a new ActivityCenterNotification and appends it to the
// []Response.ActivityCenterNotifications if the message is m.New
func (r *ReceivedMessageState) addNewActivityCenterNotification(publicKey ecdsa.PublicKey, m *Messenger, message *common.Message, responseTo *common.Message) error {
	if !message.New {
		return nil
	}

	chat, ok := r.AllChats.Load(message.LocalChatID)
	if !ok {
		return fmt.Errorf("chat ID '%s' not present", logutils.TruncateWithDot(message.LocalChatID))
	}

	// Thread muting preserves mentions and replies in the activity center.
	isNotification, notificationType := showMentionOrReplyActivityCenterNotification(publicKey, message, chat, responseTo)
	ownID := ""
	mayStartThreadOnOwnMessage := false
	if m.featureFlags.Threads && message.GetThreadId() != "" && chatShowsMentionAndReplyActivityCenterNotifications(chat) {
		ownID = crypto.PubkeyToHex(&publicKey)
		mayStartThreadOnOwnMessage = message.From != ownID
	}
	if !isNotification && !mayStartThreadOnOwnMessage {
		return nil
	}

	if chat.CommunityChat() {
		// Ignore mentions & replies in community before joining
		ok, err := m.isCommunityJoinedBeforeClock(publicKey, chat.CommunityID, message.Clock)
		if err != nil || !ok {
			return nil
		}
	}

	if mayStartThreadOnOwnMessage {
		if !isNotification {
			thread, err := m.persistence.ThreadByID(chat.ID, message.GetThreadId())
			if errors.Is(err, common.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if thread.Deleted || thread.CreatorPending || thread.CreatorID == "" || thread.CreatorID == ownID {
				return nil
			}
			parent, err := m.persistence.MessageByID(thread.ParentMessageID)
			if errors.Is(err, common.ErrRecordNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := m.prepareMessage(parent, m.httpServer); err != nil {
				return err
			}
			notification, err := m.buildMessageActivityCenterNotification(
				chat, message, parent, ActivityCenterNotificationTypeReply)
			if err != nil {
				return err
			}
			claimed, err := m.persistence.ClaimThreadStartNotificationAndSave(message, ownID, notification)
			if err != nil || !claimed {
				return err
			}
			return m.appendActivityCenterNotification(r.Response, notification)
		}
	}
	if !isNotification {
		return nil
	}

	if err := m.addMessageActivityCenterNotification(r.Response, chat, message, responseTo, notificationType); err != nil {
		return err
	}
	if mayStartThreadOnOwnMessage {
		_, _, err := m.persistence.ClaimThreadStartNotification(message, ownID)
		return err
	}
	return nil
}

// reconcileThreadStartNotification retries the earliest message once the
// thread's creator or its parent message becomes available.
func (m *Messenger) reconcileThreadStartNotification(response *MessengerResponse, chat *Chat, threadID string) error {
	if !m.featureFlags.Threads || !chatShowsMentionAndReplyActivityCenterNotifications(chat) {
		return nil
	}
	ownID := m.myHexIdentity()
	messageID, err := m.persistence.EarliestThreadMessageIDFromOthers(chat.ID, threadID, ownID)
	if err != nil || messageID == "" {
		return err
	}
	message, err := m.persistence.MessageByID(messageID)
	if err != nil {
		return err
	}
	thread, err := m.persistence.ThreadByID(chat.ID, threadID)
	if errors.Is(err, common.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if thread.Deleted || thread.CreatorPending || thread.CreatorID == "" || thread.CreatorID == ownID {
		return nil
	}
	if chat.CommunityChat() {
		ok, err := m.isCommunityJoinedBeforeClock(m.identity.PublicKey, chat.CommunityID, message.Clock)
		if err != nil || !ok {
			return nil
		}
	}
	if message.Deleted || message.DeletedForMe {
		return nil
	}
	// The message may already have notified the user, e.g. as a mention.
	existing, err := m.persistence.GetActivityCenterNotificationByID(activityCenterMessageNotificationID(message))
	if err != nil {
		return err
	}
	if existing != nil {
		_, _, err := m.persistence.ClaimThreadStartNotification(message, ownID)
		return err
	}
	parent, err := m.persistence.MessageByID(thread.ParentMessageID)
	if errors.Is(err, common.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := m.prepareMessage(message, m.httpServer); err != nil {
		return err
	}
	if err := m.prepareMessage(parent, m.httpServer); err != nil {
		return err
	}
	notification, err := m.buildMessageActivityCenterNotification(chat, message, parent, ActivityCenterNotificationTypeReply)
	if err != nil {
		return err
	}
	claimed, err := m.persistence.ClaimThreadStartNotificationAndSave(message, ownID, notification)
	if err != nil || !claimed {
		return err
	}
	return m.appendActivityCenterNotification(response, notification)
}

func (m *Messenger) retryThreadStartNotificationsForParents(state *ReceivedMessageState, messages []*common.Message) error {
	if !m.featureFlags.Threads {
		return nil
	}
	ownID := m.myHexIdentity()
	for _, parent := range messages {
		if parent.From != ownID || parent.Deleted || parent.DeletedForMe {
			continue
		}
		chat, ok := state.AllChats.Load(parent.LocalChatID)
		if !ok || !chatShowsMentionAndReplyActivityCenterNotifications(chat) {
			continue
		}
		threadIDs, err := m.persistence.unnotifiedThreadIDsByParent(chat.ID, parent.ID, ownID)
		if err != nil {
			return err
		}
		for _, threadID := range threadIDs {
			if err := m.reconcileThreadStartNotification(state.Response, chat, threadID); err != nil {
				return err
			}
		}
	}
	return nil
}

// activityCenterMessageNotificationID uses the album ID for images, so an album
// gets one notification rather than one per image.
func activityCenterMessageNotificationID(message *common.Message) cryptotypes.HexBytes {
	if image := message.GetImage(); image != nil && image.GetAlbumId() != "" {
		return cryptotypes.FromHex(image.GetAlbumId())
	}
	return cryptotypes.FromHex(message.ID)
}

func (m *Messenger) addMessageActivityCenterNotification(response *MessengerResponse, chat *Chat, message *common.Message, responseTo *common.Message, notificationType ActivityCenterType) error {
	notification, err := m.buildMessageActivityCenterNotification(chat, message, responseTo, notificationType)
	if err != nil {
		return err
	}
	return m.addActivityCenterNotification(response, notification, nil)
}

func (m *Messenger) buildMessageActivityCenterNotification(chat *Chat, message *common.Message, responseTo *common.Message, notificationType ActivityCenterType) (*ActivityCenterNotification, error) {
	image := message.GetImage()
	var albumMessages = []*common.Message{}
	if image != nil && image.GetAlbumId() != "" {
		album, err := m.persistence.albumMessages(message.LocalChatID, image.AlbumId)
		if err != nil {
			return nil, err
		}
		if m.httpServer != nil {
			err = m.prepareMessagesList(album)
			if err != nil {
				return nil, err
			}
		}

		albumMessages = album
	}

	return &ActivityCenterNotification{
		ID:            activityCenterMessageNotificationID(message),
		Name:          chat.Name,
		Message:       message,
		ReplyMessage:  responseTo,
		Type:          notificationType,
		Timestamp:     message.WhisperTimestamp,
		ChatID:        chat.ID,
		CommunityID:   chat.CommunityID,
		Author:        message.From,
		UpdatedAt:     m.GetCurrentTimeInMillis(),
		AlbumMessages: albumMessages,
		Read:          message.Seen,
	}, nil
}

func (m *Messenger) buildMessageState() *ReceivedMessageState {
	return &ReceivedMessageState{
		AllChats:              m.allChats,
		AllContacts:           m.allContacts,
		ModifiedContacts:      new(stringBoolMap),
		AllInstallations:      m.allInstallations,
		ModifiedInstallations: m.modifiedInstallations,
		TargetedInstallations: new(stringBoolMap),
		ExistingMessagesMap:   make(map[string]bool),
		EmojiReactions:        make(map[string]*EmojiReaction),
		GroupChatInvitations:  make(map[string]*GroupChatInvitation),
		Response:              &MessengerResponse{},
		Timesource:            m.getTimesource(),
		ResolvePrimaryName:    m.ResolvePrimaryName,
		CommunityLookup: func(communityID string) *communities.Community {
			c, _ := m.communitiesManager.GetByIDString(communityID)
			return c
		},
		AllBookmarks:   make(map[string]*browsers.Bookmark),
		AllTrustStatus: make(map[string]verification.TrustStatus),
	}
}

func (m *Messenger) outputToCSV(timestamp uint32, messageID cryptotypes.HexBytes, from string, topic types.ContentTopic, chatID string, msgType protobuf.ApplicationMetadataMessage_Type, parsedMessage interface{}) {
	if !m.outputCSV {
		return
	}

	msgJSON, err := json.Marshal(parsedMessage)
	if err != nil {
		m.logger.Error("could not marshall message", zap.Error(err))
		return
	}

	line := fmt.Sprintf("%d\t%s\t%s\t%s\t%s\t%s\t%s\n", timestamp, messageID.String(), from, topic.String(), chatID, msgType, msgJSON)
	_, err = m.csvFile.Write([]byte(line))
	if err != nil {
		m.logger.Error("could not write to csv", zap.Error(err))
		return
	}
}

func (m *Messenger) shouldSkipDuplicate(messageType protobuf.ApplicationMetadataMessage_Type) bool {
	// Permit re-processing of ApplicationMetadataMessage_COMMUNITY_DESCRIPTION messages,
	// as they may be queued pending receipt of decryption keys.
	allowedDuplicateTypes := map[protobuf.ApplicationMetadataMessage_Type]struct{}{
		protobuf.ApplicationMetadataMessage_COMMUNITY_DESCRIPTION: struct{}{},
	}
	if _, isAllowedDuplicate := allowedDuplicateTypes[messageType]; isAllowedDuplicate {
		return false
	}

	return true
}

func (m *Messenger) handleImportedMessages(messagesToHandle map[types.ChatFilter][]*types.ReceivedMessage) error {

	messageState := m.buildMessageState()

	logger := m.logger.With(zap.String("site", "handleImportedMessages"))
	type retryEnvelope struct {
		filter  types.ChatFilter
		message *types.ReceivedMessage
	}
	var retryMessages []retryEnvelope
	defer func() {
		if len(retryMessages) == 0 {
			return
		}
		m.handleMessagesMutex.Lock()
		defer m.handleMessagesMutex.Unlock()
		for _, retryMessage := range retryMessages {
			filter := retryMessage.filter
			m.enqueueSDSValidationRetry(&filter, retryMessage.message)
		}
	}()

	archiveContext := &types.ReceivedMessageProcessingContext{FromArchive: true}
	for filter, messages := range messagesToHandle {
		for _, shhMessage := range messages {
			shhMessage := withReceivedMessageContext(shhMessage, archiveContext)

			handleMessageResponse, err := m.messaging.HandleReceivedMessages(shhMessage)
			if err != nil {
				if errors.Is(err, sds.ErrAuthorizationFailed) {
					retryMessages = append(retryMessages, retryEnvelope{
						filter: filter, message: shhMessage,
					})
					logger.Info("deferring SDS envelope until authorization can be retried", zap.Error(err))
				} else {
					logger.Info("failed to decode messages", zap.Error(err))
				}
				continue
			}
			if handleMessageResponse == nil {
				continue
			}
			for _, retryMessage := range handleMessageResponse.RetryableMessages {
				entry := retryEnvelope{message: retryMessage}
				if retryFilter := m.messaging.ChatFilterByTopic(retryMessage.Topic.Bytes()); retryFilter != nil {
					entry.filter = *retryFilter
				}
				retryMessages = append(retryMessages, entry)
			}

			statusMessages := common.NewStatusMessages(handleMessageResponse.Messages)

			for _, msg := range statusMessages {
				logger := logger.With(zap.String("message-id", msg.TransportLayer.Message.ThirdPartyID))
				logger.Debug("processing message")

				publicKey := msg.SigPubKey()
				senderID := contacts.ContactIDFromPublicKey(publicKey)

				if len(msg.EncryptionLayer.HashRatchetInfo) != 0 {
					err := m.communitiesManager.NewHashRatchetKeys(msg.EncryptionLayer.HashRatchetInfo)
					if err != nil {
						m.logger.Warn("failed to invalidate communities description cache", zap.Error(err))
					}

				}
				// Don't process duplicates
				messageID := msg.TransportLayer.Message.ThirdPartyID
				exists, err := m.messageExists(messageID, messageState.ExistingMessagesMap)
				if err != nil {
					logger.Warn("failed to check message exists", zap.Error(err))
				}
				if exists && m.shouldSkipDuplicate(msg.ApplicationLayer.Type) {
					logger.Debug("skipping duplicate", zap.String("messageID", messageID))
					continue
				}

				var contact *contacts.Contact
				if c, ok := messageState.AllContacts.Load(senderID); ok {
					contact = c
				} else {
					c, err := contacts.BuildContact(senderID, publicKey)
					if err != nil {
						logger.Info("failed to build contact", zap.Error(err))
						continue
					}
					contact = c
					messageState.AllContacts.Store(senderID, contact)
				}
				messageState.CurrentMessageState = &CurrentMessageState{
					MessageID:        messageID,
					WhisperTimestamp: uint64(msg.TransportLayer.Message.Timestamp) * 1000,
					Contact:          contact,
					PublicKey:        publicKey,
					FromArchive:      true,
					StatusMessage:    msg,
				}

				if msg.ApplicationLayer.Payload != nil {

					logger.Debug("Handling parsed message")

					ctx, span := m.tracer.Start(trace.DeriveRemoteContext([]byte(messageID)), "Messenger.process"+msg.ApplicationLayer.Type.String(),
						oteltrace.WithAttributes(
							otelattribute.String("messageID", messageID),
							otelattribute.Stringer("messageType", msg.ApplicationLayer.Type),
							otelattribute.String("signer", crypto.PubkeyToHex(msg.ApplicationLayer.SigPubKey)),
						),
					)
					defer span.End()

					switch msg.ApplicationLayer.Type {

					case protobuf.ApplicationMetadataMessage_CHAT_MESSAGE:
						err = m.handleChatMessageProtobuf(ctx, messageState, msg.ApplicationLayer.Payload, msg, filter, true)
						if err != nil {
							logger.Warn("failed to handle ChatMessage", zap.Error(err))
							span.RecordError(errors.Wrap(err, "failed to handle ChatMessage"))
							continue
						}

					case protobuf.ApplicationMetadataMessage_PIN_MESSAGE:
						err = m.handlePinMessageProtobuf(ctx, messageState, msg.ApplicationLayer.Payload, msg, filter, true)
						if err != nil {
							logger.Warn("failed to handle PinMessage", zap.Error(err))
							span.RecordError(errors.Wrap(err, "failed to handle PinMessage"))
							continue
						}
					}
				}
			}
		}
	}

	importMessageAuthors := messageState.Response.DiscordMessageAuthors()
	if len(importMessageAuthors) > 0 {
		err := m.persistence.SaveDiscordMessageAuthors(importMessageAuthors)
		if err != nil {
			return err
		}
	}

	importMessagesToSave := messageState.Response.DiscordMessages()
	if len(importMessagesToSave) > 0 {
		m.logger.Debug("saving discord messages", zap.Int("count", len(importMessagesToSave)))
		m.handleImportMessagesMutex.Lock()
		err := m.persistence.SaveDiscordMessages(importMessagesToSave)
		if err != nil {
			m.logger.Debug("failed to save discord messages", zap.Error(err))
			m.handleImportMessagesMutex.Unlock()
			return err
		}
		m.handleImportMessagesMutex.Unlock()
	}

	messageAttachmentsToSave := messageState.Response.DiscordMessageAttachments()
	if len(messageAttachmentsToSave) > 0 {
		m.logger.Debug("saving discord message attachments", zap.Int("count", len(messageAttachmentsToSave)))
		m.handleImportMessagesMutex.Lock()
		err := m.persistence.SaveDiscordMessageAttachments(messageAttachmentsToSave)
		if err != nil {
			m.logger.Debug("failed to save discord message attachments", zap.Error(err))
			m.handleImportMessagesMutex.Unlock()
			return err
		}
		m.handleImportMessagesMutex.Unlock()
	}

	// The archive's receive pass resolves pending pins into the response
	// returned to the client after the imported targets have been saved.
	if messages := messageState.Response.Messages(); len(messages) > 0 {
		m.handleMessagesMutex.Lock()
		err := m.SaveMessages(messages)
		m.handleMessagesMutex.Unlock()
		if err != nil {
			return err
		}
	}

	// Save chats if they were modified
	if len(messageState.Response.chats) > 0 {
		err := m.saveChats(messageState.Response.Chats())
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Messenger) handleRetrievedMessages(chatWithMessages map[types.ChatFilter][]*types.ReceivedMessage, storeWakuMessages bool, fromArchive bool) (*MessengerResponse, error) {
	return m.handleRetrievedMessagesWithSDSRetries(chatWithMessages, storeWakuMessages, fromArchive, false)
}

func (m *Messenger) handleRetrievedMessagesWithSDSRetries(chatWithMessages map[types.ChatFilter][]*types.ReceivedMessage, storeWakuMessages, fromArchive, retrySDSValidation bool) (*MessengerResponse, error) {

	m.handleMessagesMutex.Lock()
	defer m.handleMessagesMutex.Unlock()

	messageState := m.buildMessageState()

	logger := m.logger.With(zap.String("site", "RetrieveAll"))

	controlledCommunitiesChatIDs, err := m.communitiesManager.GetOwnedCommunitiesChatIDs()
	if err != nil {
		logger.Error("failed to retrieve admin communities", zap.Error(err))
		return nil, err
	}

	// fetch universal chatIDs as well.
	controlledCommunitiesUniversalChatIDs, err := m.communitiesManager.GetOwnedCommunitiesUniversalChatIDs()
	if err != nil {
		logger.Info("failed to retrieve controlled communities", zap.Error(err))
	}
	for chatID, flag := range controlledCommunitiesUniversalChatIDs {
		controlledCommunitiesChatIDs[chatID] = flag
	}

	if retrySDSValidation {
		chatWithMessages = m.takeSDSValidationRetries()
	}

	batchContext := &types.ReceivedMessageProcessingContext{FromArchive: fromArchive, StoreWakuMessages: storeWakuMessages}
	var processedMessages []string
	var rejectedMessages []string
	iterator := m.retrievedMessagesIteratorFactory(chatWithMessages)
	for iterator.HasNext() {
		filter, messages := iterator.Next()

		for _, shhMessage := range messages {
			hash := cryptotypes.EncodeHex(shhMessage.Hash)
			if _, queued := m.sdsValidationRetryHashes[hash]; queued {
				continue
			}
			shhMessage := withReceivedMessageContext(shhMessage, batchContext)
			logger := logger.With(zap.String("hash", hash))
			// Indicates tha all messages in the batch have been processed correctly
			allMessagesProcessed := true

			if controlledCommunitiesChatIDs[filter.ChatID()] && shhMessage.ProcessingContext.StoreWakuMessages {
				logger.Debug("storing waku message")
				err := m.communitiesManager.StoreWakuMessage(shhMessage)
				if err != nil {
					logger.Warn("failed to store waku message", zap.Error(err))
				}
			}

			handleMessagesResponse, err := m.messaging.HandleReceivedMessages(shhMessage)
			if err != nil {
				if errors.Is(err, sds.ErrAuthorizationFailed) {
					m.enqueueSDSValidationRetry(&filter, shhMessage)
					logger.Info("deferring SDS envelope until authorization can be retried", zap.Error(err))
				} else {
					m.clearSDSValidationRetry(shhMessage)
					logger.Info("failed to process received message", zap.Error(err))
				}
				continue
			}

			if handleMessagesResponse == nil {
				m.clearSDSValidationRetry(shhMessage)
				continue
			}
			for _, retryMessage := range handleMessagesResponse.RetryableMessages {
				retryFilter := m.messaging.ChatFilterByTopic(retryMessage.Topic.Bytes())
				m.enqueueSDSValidationRetry(retryFilter, retryMessage)
			}
			m.clearSDSValidationRetry(shhMessage)

			m.messaging.MetricsPushReceivedMessages(types.ReceivedMessages{
				Filter:     filter,
				SHHMessage: shhMessage,
				Messages:   handleMessagesResponse.Messages,
			})

			m.markDeliveredMessages(handleMessagesResponse.AckedMessageIDs)

			statusMessages := common.NewStatusMessages(handleMessagesResponse.Messages)
			logger.Debug("processing messages further", zap.Int("count", len(statusMessages)))
			for _, msg := range statusMessages {
				archive := shhMessage.ProcessingContext.FromArchive
				if envelope := msg.TransportLayer.Message; envelope != nil && envelope.ProcessingContext != nil {
					archive = envelope.ProcessingContext.FromArchive
				}
				err := m.processStatusMessage(shhMessage.Hash, messageState, msg, filter, archive, logger)
				if err != nil {
					logger.Warn("failed to process application message", zap.Error(err))
					allMessagesProcessed = false
				}
			}
			m.handleInstallationActivities(handleMessagesResponse.InstallationActivities, messageState.Response)

			m.processCommunityChanges(messageState)

			if allMessagesProcessed {
				rejectedHashes := make(map[string]struct{}, len(handleMessagesResponse.RejectedEnvelopeHashes))
				for _, hash := range handleMessagesResponse.RejectedEnvelopeHashes {
					rejectedHashes[cryptotypes.EncodeHex(hash)] = struct{}{}
				}
				appendProcessed := func(hash []byte) {
					encoded := cryptotypes.EncodeHex(hash)
					if _, rejected := rejectedHashes[encoded]; rejected {
						rejectedMessages = append(rejectedMessages, encoded)
						return
					}
					processedMessages = append(processedMessages, encoded)
				}
				appendProcessed(shhMessage.Hash)
				for _, hash := range handleMessagesResponse.ConsumedEnvelopeHashes {
					if !bytes.Equal(hash, shhMessage.Hash) {
						appendProcessed(hash)
					}
				}
			}
		}
	}

	response, err := m.saveDataAndPrepareResponse(messageState)
	if err != nil {
		return nil, err
	}
	processedAt := m.getTimesource().GetCurrentTime()
	if err := m.persistence.MarkSDSMessagesProcessed(messageState.processedSDSMessages, processedAt); err != nil {
		logger.Warn("failed to persist processed SDS messages", zap.Error(err))
	}
	if len(processedMessages) != 0 {
		if err := m.messaging.ConfirmMessagesProcessed(processedMessages, processedAt); err != nil {
			logger.Warn("failed to confirm processed messages", zap.Error(err))
		}
	}
	if len(rejectedMessages) != 0 {
		if err := m.messaging.ConfirmRejectedMessagesProcessed(rejectedMessages, m.getTimesource().GetCurrentTime()); err != nil {
			logger.Warn("failed to confirm rejected messages", zap.Error(err))
		}
	}
	return response, nil
}

func shouldDeduplicateSDSMessage(application common.ApplicationLayer) bool {
	switch application.Type {
	case protobuf.ApplicationMetadataMessage_EMOJI_REACTION,
		protobuf.ApplicationMetadataMessage_EDIT_MESSAGE,
		protobuf.ApplicationMetadataMessage_DELETE_MESSAGE,
		protobuf.ApplicationMetadataMessage_PIN_MESSAGE:
		return true
	case protobuf.ApplicationMetadataMessage_COMMUNITY_REQUEST_TO_JOIN:
		// Legacy join requests can be byte-identical across independent sends.
		var request protobuf.CommunityRequestToJoin
		return proto.Unmarshal(application.Payload, &request) == nil && len(request.RequestNonce) > 0
	default:
		return false
	}
}

func (m *Messenger) processStatusMessage(
	hash []byte,
	messageState *ReceivedMessageState,
	msg *common.StatusMessage,
	filter types.ChatFilter,
	fromArchive bool,
	logger *zap.Logger) error {
	messageID := cryptotypes.EncodeHex(msg.ApplicationLayer.ID)

	if msg.SDSWrapped && msg.ApplicationDecodeError != nil {
		// A repeat delivery of the same application bytes cannot fix decoding.
		logger.Warn("discarding malformed SDS application message", zap.Error(msg.ApplicationDecodeError))
		return nil
	}
	deduplicateSDS := msg.SDSWrapped && shouldDeduplicateSDSMessage(msg.ApplicationLayer)
	if deduplicateSDS {
		if messageState.processedSDSMessages[messageID] {
			return nil
		}
		processed, err := m.persistence.IsSDSMessageProcessed(messageID)
		if err != nil {
			return errors.Wrap(err, "failed to check processed SDS message")
		}
		if processed {
			return nil
		}
	}

	logger = logger.With(zap.String("message-id", messageID))
	ctx, span := m.tracer.Start(trace.DeriveRemoteContext([]byte(messageID)), "Messenger.process_"+msg.ApplicationLayer.Type.String(),
		oteltrace.WithAttributes(
			otelattribute.String("hash", cryptotypes.EncodeHex(hash)),
			otelattribute.String("messageID", messageID),
			otelattribute.Stringer("messageType", msg.ApplicationLayer.Type),
			otelattribute.String("signer", crypto.PubkeyToHex(msg.ApplicationLayer.SigPubKey)),
		),
	)
	defer span.End()

	publicKey := msg.SigPubKey()

	m.handleInstallations(msg.EncryptionLayer.Installations)

	senderID := contacts.ContactIDFromPublicKey(publicKey)
	ownID := contacts.ContactIDFromPublicKey(m.IdentityPublicKey())
	logger.Info("processing message", zap.Any("type", msg.ApplicationLayer.Type), zap.String("senderID", senderID))

	if senderID == ownID {
		// Skip own messages of certain types
		if msg.ApplicationLayer.Type == protobuf.ApplicationMetadataMessage_CONTACT_CODE_ADVERTISEMENT {
			return nil
		}
	}

	contact, contactFound := messageState.AllContacts.Load(senderID)

	// Check for messages from blocked users
	if contactFound && contact.Blocked {
		return nil
	}

	// Don't process duplicates
	exists, err := m.messageExists(messageID, messageState.ExistingMessagesMap)
	if err != nil {
		logger.Warn("failed to check message exists", zap.Error(err))
	}
	if exists && m.shouldSkipDuplicate(msg.ApplicationLayer.Type) {
		logger.Debug("skipping duplicate", zap.String("messageID", messageID))
		return nil
	}

	if !contactFound {
		c, err := contacts.BuildContact(senderID, publicKey)
		if err != nil {
			err = errors.Wrap(err, "failed to build contact")
			span.RecordError(err)
			return err
		}
		contact = c
		if msg.ApplicationLayer.Type != protobuf.ApplicationMetadataMessage_PUSH_NOTIFICATION_QUERY {
			messageState.AllContacts.Store(senderID, contact)
		}
	}
	messageState.CurrentMessageState = &CurrentMessageState{
		MessageID:        messageID,
		WhisperTimestamp: uint64(msg.TransportLayer.Message.Timestamp) * 1000,
		Contact:          contact,
		PublicKey:        publicKey,
		FromArchive:      fromArchive,
		StatusMessage:    msg,
	}

	if msg.ApplicationLayer.Payload != nil {
		err := m.dispatchToHandler(ctx, messageState, msg.ApplicationLayer.Payload, msg, filter, fromArchive)
		if err != nil {
			logger.Warn("failed to process protobuf", zap.String("type", msg.ApplicationLayer.Type.String()), zap.Error(err))
			if m.unhandledMessagesTracker != nil {
				m.unhandledMessagesTracker(msg, err)
			}
			err = errors.Wrap(err, "failed to process protobuf")
			span.RecordError(err)
			return err
		}
		logger.Debug("Handled parsed message")
		if deduplicateSDS {
			if messageState.processedSDSMessages == nil {
				messageState.processedSDSMessages = make(map[string]bool)
			}
			messageState.processedSDSMessages[messageID] = true
		}
	} else {
		logger.Debug("parsed message is nil")
		span.AddEvent("app layer message payload is nil")
	}

	return nil
}

func (m *Messenger) markDeliveredMessages(acks []cryptotypes.HexBytes) {
	messageIDs := make([]string, 0, len(acks))
	for _, ack := range acks {
		messageIDs = append(messageIDs, ack.String())
	}
	m.markDeliveredMessageIDs(messageIDs)
}

func (m *Messenger) markDeliveredMessageIDs(messageIDs []string) {
	for _, messageID := range messageIDs {
		m.markDeliveredMessage(messageID)
	}
}

func (m *Messenger) markDeliveredMessage(messageID string) {
	m.messageStatusMu.Lock()
	defer m.messageStatusMu.Unlock()

	m.logger.Debug("marking outgoing message delivered", zap.String("messageID", messageID))

	// First, so that a failed send can't mark the message as failed anymore.
	err := m.UpdateRawMessageSent(messageID, true)
	if err != nil {
		m.logger.Debug("can't set raw message as sent", zap.Error(err))
	}

	m.handleEditSent(messageID)
	if m.hasFailedEdit(messageID) {
		return
	}

	err = m.UpdateMessageOutgoingStatus(messageID, common.OutgoingStatusDelivered)
	if err != nil {
		m.logger.Debug("Can't set message status as delivered", zap.Error(err))
	}

	//send signal to client that message status updated
	if m.config.messengerSignalsHandler != nil {
		message, err := m.persistence.MessageByID(messageID)
		if err != nil {
			m.logger.Debug("Can't get message from database", zap.Error(err))
			return
		}
		m.config.messengerSignalsHandler.MessageDelivered(message.LocalChatID, messageID)
	}
}

func (m *Messenger) deleteNotification(response *MessengerResponse, installationID string) error {
	notification, err := m.persistence.GetActivityCenterNotificationByID(cryptotypes.FromHex(installationID))
	if err != nil {
		return err
	}

	if notification == nil {
		return nil
	}

	updatedAt := m.GetCurrentTimeInMillis()
	notification.UpdatedAt = updatedAt
	notification.Deleted = true
	// we shouldn't sync deleted notification here,
	// as the same user on different devices will receive the same message(CommunityCancelRequestToJoin) ?
	err = m.persistence.DeleteActivityCenterNotificationByID(cryptotypes.FromHex(installationID), updatedAt)
	if err != nil {
		m.logger.Error("failed to delete notification from Activity Center", zap.Error(err))
		return err
	}

	// sending signal to client to remove the activity center notification from UI
	response.AddActivityCenterNotification(notification)
	return nil
}

func (m *Messenger) saveDataAndPrepareResponse(messageState *ReceivedMessageState) (*MessengerResponse, error) {
	var err error
	var contactsToSave []*contacts.Contact
	messageState.ModifiedContacts.Range(func(id string, value bool) (shouldContinue bool) {
		contact, ok := messageState.AllContacts.Load(id)
		if ok {
			contactsToSave = append(contactsToSave, contact)
			messageState.Response.AddContact(contact)

			_, ok := m.allContacts.Load(id)
			if !ok {
				// If the contact is not in the allContacts map, it means it's a new contact
				// and we need to add it to the allContacts map.
				m.allContacts.Store(id, contact)
			}
		}
		return true
	})

	// Hydrate chat alias and identicon
	for id := range messageState.Response.chats {
		chat, _ := messageState.AllChats.Load(id)
		if chat == nil {
			continue
		}
		if chat.OneToOne() {
			contact, ok := m.allContacts.Load(chat.ID)
			if ok {
				chat.Alias = contact.Alias
				chat.Identicon = contact.Identicon
			}
		}

		messageState.Response.AddChat(chat)
	}

	messageState.ModifiedInstallations.Range(func(id string, value bool) (shouldContinue bool) {
		installation, ok := messageState.AllInstallations.Load(id)
		if !ok || installation == nil {
			m.logger.Debug("skipping modified installation no longer in cache", zap.String("installation-id", id))
			return true
		}
		messageState.Response.AddInstallation(installation)
		if installation.InstallationMetadata != nil {
			err = m.setInstallationMetadata(id, installation.InstallationMetadata)
			if err != nil {
				return false
			}
		}

		targeted, _ := messageState.TargetedInstallations.Load(id)
		if targeted {
			if installation.Enabled {
				// Delete AC notif since the installation is now enabled
				err = m.deleteNotification(messageState.Response, id)
				if err != nil {
					m.logger.Error("error deleting notification", zap.Error(err))
					return false
				}
			} else if id != m.installationID {
				// Add activity center notification when we receive a new installation
				notification := &ActivityCenterNotification{
					ID:             cryptotypes.FromHex(id),
					Type:           ActivityCenterNotificationTypeNewInstallationReceived,
					InstallationID: id,
					Timestamp:      m.getTimesource().GetCurrentTime(),
					Read:           false,
					Deleted:        false,
					UpdatedAt:      m.GetCurrentTimeInMillis(),
				}

				err = m.addActivityCenterNotification(messageState.Response, notification, nil)
				if err != nil {
					return false
				}
			}
		}

		return true
	})
	if err != nil {
		return nil, err
	}

	if err := m.saveReceivedMessages(messageState.Response); err != nil {
		return nil, err
	}

	if len(messageState.Response.chats) > 0 {
		err = m.saveChats(messageState.Response.Chats())
		if err != nil {
			return nil, err
		}
	}

	messagesToSave := messageState.Response.Messages()
	if len(messagesToSave) > 0 {
		m.touchThreadActivity(messagesToSave, func(message *common.Message) bool { return message.New })
		if err := m.updateThreadFollowsFromMessages(messagesToSave, messageState.Response); err != nil {
			return nil, err
		}
		// Metadata may have been summarized before the root was saved.
		for _, message := range messagesToSave {
			if message.GetStartsThread() && message.GetThreadId() == "" {
				if err := m.addAffectedThreadToResponse(messageState.Response, message); err != nil {
					return nil, err
				}
			}
		}
	}

	for _, emojiReaction := range messageState.EmojiReactions {
		messageState.Response.AddEmojiReaction(emojiReaction)
	}

	for _, groupChatInvitation := range messageState.GroupChatInvitations {
		messageState.Response.Invitations = append(messageState.Response.Invitations, groupChatInvitation)
	}

	if len(contactsToSave) > 0 {
		err = m.persistence.SaveContacts(contactsToSave)
		if err != nil {
			return nil, err
		}
	}

	newMessagesIds := map[string]struct{}{}
	for _, message := range messagesToSave {
		if message.New {
			newMessagesIds[message.ID] = struct{}{}
		}
	}

	messagesWithResponses, err := m.pullMessagesAndResponsesFromDB(messagesToSave)
	if err != nil {
		return nil, err
	}
	messagesByID := map[string]*common.Message{}
	for _, message := range messagesWithResponses {
		messagesByID[message.ID] = message
	}
	messageState.Response.SetMessages(messagesWithResponses)
	err = m.addThreadsToResponse(messageState.Response, messagesWithResponses)
	if err != nil {
		return nil, err
	}

	notificationsEnabled, err := m.settings.GetAllowNotifications()
	if err != nil {
		return nil, err
	}

	profilePicturesVisibility, err := m.settings.GetProfilePicturesVisibility()
	if err != nil {
		return nil, err
	}

	err = m.prepareMessages(messageState.Response.messages)
	if err != nil {
		return nil, err
	}

	for _, message := range messageState.Response.messages {
		if _, ok := newMessagesIds[message.ID]; ok {
			message.New = true
			target := messagesByID[message.GetResponseTo()]
			if !target.CanBeReplyTargetIn(message.LocalChatID) {
				target = nil
			}

			if notificationsEnabled {
				// Create notification body to be eventually passed to `localnotifications.SendMessageNotifications()`
				if err = messageState.addNewMessageNotification(m, m.settings, m.identity.PublicKey, message, target, profilePicturesVisibility); err != nil {
					return nil, err
				}
			}

			// Create activity center notification body to be eventually passed to `activitycenter.SendActivityCenterNotifications()`
			if err = messageState.addNewActivityCenterNotification(m.identity.PublicKey, m, message, target); err != nil {
				return nil, err
			}
		}
	}

	// Let ordinary Mention and Reply notifications from this batch take precedence.
	if err := m.retryThreadStartNotificationsForParents(messageState, messagesToSave); err != nil {
		return nil, err
	}

	// Reset installations
	m.modifiedInstallations = new(stringBoolMap)

	if len(messageState.AllBookmarks) > 0 {
		bookmarks, err := m.storeSyncBookmarks(messageState.AllBookmarks)
		if err != nil {
			return nil, err
		}
		messageState.Response.AddBookmarks(bookmarks)
	}

	if len(messageState.AllVerificationRequests) > 0 {
		for _, vr := range messageState.AllVerificationRequests {
			messageState.Response.AddVerificationRequest(vr)
		}
	}

	if len(messageState.AllTrustStatus) > 0 {
		messageState.Response.AddTrustStatuses(messageState.AllTrustStatus)
	}

	// Hydrate pinned messages
	for _, pinnedMessage := range messageState.Response.PinMessages() {
		if pinnedMessage.Pinned {
			pinnedMessage.Message = &common.PinnedMessage{
				Message:  messageState.Response.GetMessage(pinnedMessage.MessageId),
				PinnedBy: pinnedMessage.From,
				PinnedAt: pinnedMessage.Clock,
			}
		}
	}

	return messageState.Response, nil
}

func (m *Messenger) storeSyncBookmarks(bookmarkMap map[string]*browsers.Bookmark) ([]*browsers.Bookmark, error) {
	var bookmarks []*browsers.Bookmark
	for _, bookmark := range bookmarkMap {
		bookmarks = append(bookmarks, bookmark)
	}
	return m.browserDatabase.StoreSyncBookmarks(bookmarks)
}

func (m *Messenger) MessageByID(id string) (*common.Message, error) {
	msg, err := m.persistence.MessageByID(id)
	if err != nil {
		return nil, err
	}
	err = m.prepareMessage(msg, m.httpServer)
	if err != nil {
		return nil, err
	}
	return msg, nil
}

// messageWithAlbumByID returns the requested message first, followed by the
// other visible images in its album, if any.
func (m *Messenger) messageWithAlbumByID(chatID, id string) ([]*common.Message, error) {
	message, err := m.persistence.visibleMessageByID(chatID, id)
	if err != nil {
		return nil, err
	}
	if err := m.prepareMessage(message, m.httpServer); err != nil {
		return nil, err
	}
	messages := []*common.Message{message}
	albumID := message.GetImage().GetAlbumId()
	if albumID == "" || message.Deleted || message.DeletedForMe {
		return messages, nil
	}
	album, err := m.persistence.queryAlbumMessages(chatID, albumID, true)
	if err != nil {
		return nil, err
	}
	for _, image := range album {
		if image.ID == id || image.Deleted || image.DeletedForMe {
			continue
		}
		if err := m.prepareMessage(image, m.httpServer); err != nil {
			return nil, err
		}
		messages = append(messages, image)
	}
	return messages, nil
}

func (m *Messenger) MessagesExist(ids []string) (map[string]bool, error) {
	return m.persistence.MessagesExist(ids)
}

func (m *Messenger) FirstUnseenMessageID(chatID string) (string, error) {
	return m.persistence.FirstUnseenMessageID(chatID)
}

func (m *Messenger) latestIncomingMessageClock(chatID string) (uint64, error) {
	return m.persistence.latestIncomingMessageClock(chatID)
}

func (m *Messenger) MessageByChatID(chatID, threadID, cursor string, limit int) ([]*common.Message, string, error) {
	chat, err := m.persistence.Chat(chatID)
	if err != nil {
		return nil, "", err
	}

	if chat == nil {
		return nil, "", ErrChatNotFound
	}

	var msgs []*common.Message
	var nextCursor string

	if chat.Timeline() {
		var chatIDs = []string{"@" + contacts.ContactIDFromPublicKey(&m.identity.PublicKey)}
		m.allContacts.Range(func(contactID string, contact *contacts.Contact) (shouldContinue bool) {
			if contact.Added() {
				chatIDs = append(chatIDs, "@"+contact.ID)
			}
			return true
		})
		msgs, nextCursor, err = m.persistence.MessageByChatIDs(chatIDs, cursor, limit)
		if err != nil {
			return nil, "", err
		}
	} else {
		msgs, nextCursor, err = m.persistence.MessageByChatID(chatID, threadID, cursor, limit, m.featureFlags.Threads)
		if err != nil {
			return nil, "", err
		}

	}

	err = m.prepareMessagesList(msgs)
	if err != nil {
		return nil, "", err
	}

	return msgs, nextCursor, nil
}

func (m *Messenger) prepareMessages(messages map[string]*common.Message) error {
	for idx := range messages {
		err := m.prepareMessage(messages[idx], m.httpServer)
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Messenger) prepareMessagesList(messages []*common.Message) error {
	for idx := range messages {
		err := m.prepareMessage(messages[idx], m.httpServer)
		if err != nil {
			return err
		}
	}
	return nil
}

func extractQuotedImages(messages []*common.Message, s *media.Server) []string {
	var quotedImages []string

	for _, message := range messages {
		if message.ChatMessage != nil && message.ChatMessage.ContentType == protobuf.ChatMessage_IMAGE {
			quotedImages = append(quotedImages, s.MakeImageURL(message.ID))
		}
	}
	return quotedImages
}

func (m *Messenger) prepareTokenData(tokenData *ActivityTokenData, s *media.Server) error {
	if tokenData.TokenType == int(protobuf.CommunityTokenType_ERC721) {
		tokenData.ImageURL = s.MakeWalletCollectibleImagesURL(tokenData.CollectibleID)
	} else if tokenData.TokenType == int(protobuf.CommunityTokenType_ERC20) {
		tokenData.ImageURL = s.MakeCommunityTokenImagesURL(tokenData.CommunityID, tokenData.ChainID, tokenData.Symbol)
	}
	return nil
}

// resolveMentionedNames fills MentionedNames from the in-memory contacts map
// with the client's name priority, falling back to the generated alias for
// keys without a contact. Mentions that are not public keys are skipped.
func (m *Messenger) resolveMentionedNames(msg *common.Message) {
	msg.MentionedNames = nil
	for _, pubKey := range msg.Mentions {
		if pubKey == common.EveryoneMentionTag {
			continue
		}
		var name string
		if contact, ok := m.allContacts.loadIncludingSelf(pubKey); ok && contact != nil {
			name = contact.PrimaryName()
		}
		if name == "" {
			generated, err := alias.GenerateFromPublicKeyString(pubKey)
			if err != nil {
				continue
			}
			name = generated
		}
		if msg.MentionedNames == nil {
			msg.MentionedNames = make(map[string]string, len(msg.Mentions))
		}
		msg.MentionedNames[pubKey] = name
	}
}

func (m *Messenger) prepareMessage(msg *common.Message, s *media.Server) error {
	defer m.resolveThreadLinkPreviews(msg)
	m.resolveMentionedNames(msg)
	if s == nil {
		return nil
	}
	if msg.QuotedMessage != nil && msg.QuotedMessage.ContentType == int64(protobuf.ChatMessage_IMAGE) {
		msg.QuotedMessage.ImageLocalURL = s.MakeImageURL(msg.QuotedMessage.ID)

		quotedMessage, err := m.MessageByID(msg.QuotedMessage.ID)
		if err != nil {
			return err
		}
		if quotedMessage == nil {
			return errors.New("message not found")
		}

		if quotedMessage.ChatMessage != nil {
			image := quotedMessage.ChatMessage.GetImage()
			albumID := quotedMessage.ChatMessage.GetImage().AlbumId

			if image != nil && image.GetAlbumId() != "" {
				albumMessages, err := m.persistence.albumMessages(quotedMessage.LocalChatID, albumID)
				if err != nil {
					return err
				}

				quotedImages := extractQuotedImages(albumMessages, s)
				quotedImagesJSON, err := json.Marshal(quotedImages)
				if err != nil {
					return err
				}

				msg.QuotedMessage.AlbumImages = quotedImagesJSON
			}
		}
	}
	if msg.QuotedMessage != nil && msg.QuotedMessage.ContentType == int64(protobuf.ChatMessage_AUDIO) {
		msg.QuotedMessage.AudioLocalURL = s.MakeAudioURL(msg.QuotedMessage.ID)
	}
	if msg.QuotedMessage != nil && msg.QuotedMessage.ContentType == int64(protobuf.ChatMessage_STICKER) {
		msg.QuotedMessage.HasSticker = true
	}
	if msg.QuotedMessage != nil && msg.QuotedMessage.ContentType == int64(protobuf.ChatMessage_DISCORD_MESSAGE) {
		dm := msg.QuotedMessage.DiscordMessage
		exists, err := m.persistence.HasDiscordMessageAuthorImagePayload(dm.Author.Id)
		if err != nil {
			return err
		}

		if exists {
			msg.QuotedMessage.DiscordMessage.Author.LocalUrl = s.MakeDiscordAuthorAvatarURL(dm.Author.Id)
		}
	}

	if msg.ContentType == protobuf.ChatMessage_IMAGE {
		msg.ImageLocalURL = s.MakeImageURL(msg.ID)
	}

	if msg.ContentType == protobuf.ChatMessage_DISCORD_MESSAGE {

		dm := msg.GetDiscordMessage()
		exists, err := m.persistence.HasDiscordMessageAuthorImagePayload(dm.Author.Id)
		if err != nil {
			return err
		}

		if exists {
			dm.Author.LocalUrl = s.MakeDiscordAuthorAvatarURL(dm.Author.Id)
		}

		for idx, attachment := range dm.Attachments {
			if strings.Contains(attachment.ContentType, "image") {
				hasPayload, err := m.persistence.HasDiscordMessageAttachmentPayload(attachment.Id, dm.Id)
				if err != nil {
					m.logger.Error("failed to check if message attachment exist", zap.Error(err))
					continue
				}
				if hasPayload {
					localURL := s.MakeDiscordAttachmentURL(dm.Id, attachment.Id)
					dm.Attachments[idx].LocalUrl = localURL
				}
			}
		}
		msg.Payload = &protobuf.ChatMessage_DiscordMessage{
			DiscordMessage: dm,
		}
	}
	if msg.ContentType == protobuf.ChatMessage_AUDIO {
		msg.AudioLocalURL = s.MakeAudioURL(msg.ID)
	}
	if msg.ContentType == protobuf.ChatMessage_STICKER {
		msg.StickerLocalURL = s.MakeStickerURL(msg.GetSticker().Hash)
	}
	msg.LinkPreviews = msg.ConvertFromProtoToLinkPreviews(s.MakeLinkPreviewThumbnailURL, s.MakeLinkPreviewFaviconURL)
	msg.StatusLinkPreviews = msg.ConvertFromProtoToStatusLinkPreviews(s.MakeStatusLinkPreviewThumbnailURL)

	return nil
}

func (m *Messenger) AllMessageByChatIDWhichMatchTerm(chatID string, searchTerm string, caseSensitive bool) ([]*common.Message, error) {
	_, err := m.persistence.Chat(chatID)
	if err != nil {
		return nil, err
	}

	messages, err := m.persistence.AllMessageByChatIDWhichMatchTerm(chatID, searchTerm, caseSensitive)
	if err != nil {
		return nil, err
	}

	return m.filterOutHiddenChatMessages(messages)

}

func (m *Messenger) AllMessagesFromThreadWhichMatchTerm(chatID, threadID, searchTerm string, caseSensitive bool) ([]*common.Message, error) {
	if _, err := m.persistence.ThreadByID(chatID, threadID); err != nil {
		return nil, err
	}
	messages, err := m.persistence.AllMessagesFromThreadWhichMatchTerm(chatID, threadID, searchTerm, caseSensitive)
	if err != nil {
		return nil, err
	}
	return m.filterOutHiddenChatMessages(messages)
}

func (m *Messenger) AllMessagesFromChatsAndCommunitiesWhichMatchTerm(communityIds []string, chatIds []string, searchTerm string, caseSensitive bool) ([]*common.Message, error) {
	messages, err := m.persistence.AllMessagesFromChatsAndCommunitiesWhichMatchTerm(communityIds, chatIds, searchTerm, caseSensitive)
	if err != nil {
		return nil, err
	}

	messages, err = m.filterOutHiddenChatMessages(messages)
	if err != nil {
		return nil, err
	}
	for _, message := range messages {
		m.resolveMentionedNames(message)
	}
	return messages, nil
}

func (m *Messenger) filterOutHiddenChatMessages(messages []*common.Message) ([]*common.Message, error) {
	communitiesCache := make(map[string]*communities.Community)
	chatVisibilityCache := make(map[string]bool)
	var filteredMessages []*common.Message

	for _, message := range messages {
		chatID := message.LocalChatID
		if visible, cached := chatVisibilityCache[chatID]; cached {
			if visible {
				filteredMessages = append(filteredMessages, message)
			}
			continue
		}

		chat, ok := m.allChats.Load(chatID)
		if !ok {
			return nil, ErrChatNotFoundError
		}

		if chat.CommunityID == "" {
			filteredMessages = append(filteredMessages, message)
			continue
		}

		community, ok := communitiesCache[chat.CommunityID]
		if !ok {
			communityID, err := hexutil.Decode(chat.CommunityID)
			if err != nil {
				return nil, err
			}
			comm, err := m.communitiesManager.GetByID(communityID)
			if err != nil {
				if err == communities.ErrOrgNotFound {
					continue
				}
				return nil, err
			}
			communitiesCache[chat.CommunityID] = comm
			community = comm
		}

		canView := community.CanView(&m.identity.PublicKey, chat.CommunityChannelID())
		chatVisibilityCache[chatID] = canView

		if canView {
			filteredMessages = append(filteredMessages, message)
		}
	}

	return filteredMessages, nil
}

func (m *Messenger) SaveMessages(messages []*common.Message) error {
	if m.featureFlags.Threads {
		return m.persistence.SaveMessagesWithThreadNameUpdates(messages)
	}

	return m.persistence.SaveMessages(messages)
}

func (m *Messenger) DeleteMessage(id string) error {
	if err := m.persistence.DeleteMessage(id); err != nil {
		return err
	}
	m.signalSession.SendSectionUnreadCountsChanged()
	return nil
}

func (m *Messenger) DeleteMessagesByChatID(id string) error {
	if err := m.persistence.DeleteMessagesByChatID(id); err != nil {
		return err
	}
	m.signalSession.SendSectionUnreadCountsChanged()
	return nil
}

func (m *Messenger) markMessageAsUnreadImpl(chatID string, messageID string) (uint64, uint64, error) {
	count, countWithMentions, err := m.persistence.MarkMessageAsUnread(chatID, messageID)

	if err != nil {
		return 0, 0, err
	}
	defer m.signalSession.SendSectionUnreadCountsChanged()

	chat, err := m.persistence.Chat(chatID)
	if err != nil {
		return 0, 0, err
	}
	m.allChats.Store(chatID, chat)
	return count, countWithMentions, nil
}

func (m *Messenger) MarkMessageAsUnread(chatID string, messageID string) (*MessengerResponse, error) {
	message, err := m.persistence.MessageByID(messageID)
	if err != nil {
		return nil, err
	}
	if message.LocalChatID != chatID {
		return nil, fmt.Errorf("message %s does not belong to chat %s", messageID, chatID)
	}

	response := &MessengerResponse{}
	threadID := ""
	if m.featureFlags.Threads {
		threadID = message.GetThreadId()
	}
	if threadID != "" {
		thread, err := m.persistence.ThreadByID(chatID, threadID)
		if err != nil {
			return nil, err
		}
		if thread.Deleted {
			return nil, ErrThreadDeleted
		}
		if err := m.persistence.MarkThreadMessageAsUnread(chatID, threadID, messageID); err != nil {
			return nil, err
		}
		defer m.signalSession.SendSectionUnreadCountsChanged()
		thread, err = m.persistence.ThreadWithSummaryByID(chatID, threadID)
		if err != nil {
			return nil, err
		}
		response.AddThread(thread)
	} else {
		count, countWithMentions, err := m.markMessageAsUnreadImpl(chatID, messageID)
		if err != nil {
			return nil, err
		}
		response.AddSeenAndUnseenMessages(&SeenUnseenMessages{
			ChatID:            chatID,
			Count:             count,
			CountWithMentions: countWithMentions,
			Seen:              false,
		})
	}

	ids, err := m.persistence.GetMessageIdsWithGreaterTimestamp(chatID, threadID, messageID)
	if err != nil {
		return nil, err
	}

	hexBytesIds := []cryptotypes.HexBytes{}
	for _, id := range ids {
		hexBytesIds = append(hexBytesIds, cryptotypes.FromHex(id))
	}

	updatedAt := m.GetCurrentTimeInMillis()
	notifications, err := m.persistence.MarkActivityCenterNotificationsUnread(hexBytesIds, updatedAt)
	if err != nil {
		return nil, err
	}
	m.populateActivityCenterThreadNames(notifications)

	response.AddActivityCenterNotifications(notifications)

	return response, nil
}

// MarkMessagesSeen marks messages with `ids` as seen in the chat `chatID`.
// It returns the number of affected messages or error. If there is an error,
// the number of affected messages is always zero.
func (m *Messenger) markMessagesSeenImpl(chatID string, ids []string) (uint64, uint64, *Chat, error) {
	count, countWithMentions, err := m.persistence.MarkMessagesSeen(chatID, ids)
	if err != nil {
		return 0, 0, nil, err
	}
	defer m.signalSession.SendSectionUnreadCountsChanged()
	chat, err := m.persistence.Chat(chatID)
	if err != nil {
		return 0, 0, nil, err
	}
	if chat != nil {
		m.allChats.Store(chatID, chat)
	}
	return count, countWithMentions, chat, nil
}

// Deprecated: Use MarkMessagesRead instead
func (m *Messenger) MarkMessagesSeen(chatID string, ids []string) (uint64, uint64, []*ActivityCenterNotification, error) {
	count, countWithMentions, _, err := m.markMessagesSeenImpl(chatID, ids)
	if err != nil {
		return 0, 0, nil, err
	}

	hexBytesIds := []cryptotypes.HexBytes{}
	for _, id := range ids {
		hexBytesIds = append(hexBytesIds, cryptotypes.FromHex(id))
	}

	// Mark notifications as read in the database
	updatedAt := m.GetCurrentTimeInMillis()
	err = m.persistence.MarkActivityCenterNotificationsRead(hexBytesIds, updatedAt)
	if err != nil {
		return 0, 0, nil, err
	}

	notifications, err := m.persistence.GetActivityCenterNotificationsByID(hexBytesIds)
	if err != nil {
		return 0, 0, nil, err
	}
	m.populateActivityCenterThreadNames(notifications)

	return count, countWithMentions, notifications, nil
}

func (m *Messenger) MarkMessagesRead(chatID string, ids []string) (*MessengerResponse, error) {
	count, countWithMentions, _, err := m.markMessagesSeenImpl(chatID, ids)
	if err != nil {
		return nil, err
	}

	response := &MessengerResponse{}
	response.AddSeenAndUnseenMessages(&SeenUnseenMessages{
		ChatID:            chatID,
		Count:             count,
		CountWithMentions: countWithMentions,
		Seen:              true,
	})

	hexBytesIds := []cryptotypes.HexBytes{}
	for _, id := range ids {
		hexBytesIds = append(hexBytesIds, cryptotypes.FromHex(id))
	}

	// Mark notifications as read in the database
	updatedAt := m.GetCurrentTimeInMillis()
	err = m.persistence.MarkActivityCenterNotificationsRead(hexBytesIds, updatedAt)
	if err != nil {
		return nil, err
	}

	notifications, err := m.persistence.GetActivityCenterNotificationsByID(hexBytesIds)
	if err != nil {
		return nil, err
	}
	m.populateActivityCenterThreadNames(notifications)

	response.AddActivityCenterNotifications(notifications)

	return response, nil
}

func (m *Messenger) syncChatMessagesRead(ctx context.Context, chatID string, clock uint64, rawMessageHandler RawMessageHandler) error {
	if !m.hasPairedDevices() {
		return nil
	}

	_, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncChatMessagesRead{
		Clock: clock,
		Id:    chatID,
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_CHAT_MESSAGES_READ,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)

	return err
}

func (m *Messenger) syncThreadMessagesRead(ctx context.Context, chatID, threadID string, clock uint64, rawMessageHandler RawMessageHandler) error {
	if !m.hasPairedDevices() {
		return nil
	}

	_, chat := m.getLastClockWithRelatedChat()

	syncMessage := &protobuf.SyncThreadMessagesRead{
		Clock:    clock,
		ChatId:   chatID,
		ThreadId: threadID,
	}
	encodedMessage, err := proto.Marshal(syncMessage)
	if err != nil {
		return err
	}

	rawMessage := common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     encodedMessage,
		MessageType: protobuf.ApplicationMetadataMessage_SYNC_THREAD_MESSAGES_READ,
		ResendType:  common.ResendTypeDataSync,
	}

	_, err = rawMessageHandler(ctx, rawMessage)
	return err
}

func (m *Messenger) markAllRead(chatID string, clock uint64, shouldBeSynced bool) error {
	chat, ok := m.allChats.Load(chatID)
	if !ok {
		return ErrChatNotFoundError
	}

	_, _, err := m.persistence.MarkAllRead(chatID, clock)
	if err != nil {
		return err
	}
	defer m.signalSession.SendSectionUnreadCountsChanged()

	if shouldBeSynced {
		err := m.syncChatMessagesRead(context.Background(), chatID, clock, m.dispatchMessage)
		if err != nil {
			return err
		}
	}

	chat.ReadMessagesAtClockValue = clock
	chat.Highlight = false

	chat.UnviewedMessagesCount = 0
	chat.UnviewedMentionsCount = 0

	if chat.LastMessage != nil {
		chat.LastMessage.Seen = true
	}

	// TODO(samyoul) remove storing of an updated reference pointer?
	m.allChats.Store(chat.ID, chat)
	return m.persistence.SaveChats([]*Chat{chat})
}

func (m *Messenger) markThreadRead(chatID, threadID string, clock uint64, shouldBeSynced bool) error {
	_, _, err := m.persistence.MarkThreadRead(chatID, threadID, clock)
	if err != nil {
		return err
	}
	defer m.signalSession.SendSectionUnreadCountsChanged()

	if shouldBeSynced {
		return m.syncThreadMessagesRead(context.Background(), chatID, threadID, clock, m.dispatchMessage)
	}

	return nil
}

func (m *Messenger) MarkAllRead(ctx context.Context, chatID string) (*MessengerResponse, error) {
	response := &MessengerResponse{}

	notifications, err := m.DismissAllActivityCenterNotificationsFromChatID(ctx, chatID, m.GetCurrentTimeInMillis())
	if err != nil {
		return nil, err
	}
	response.AddActivityCenterNotifications(notifications)

	clock, _ := m.latestIncomingMessageClock(chatID)

	if clock == 0 {
		chat, ok := m.allChats.Load(chatID)
		if !ok {
			return nil, ErrChatNotFoundError
		}
		clock, _ = chat.NextClockAndTimestamp(m.getTimesource())
	}

	err = m.markAllRead(chatID, clock, true)
	if err != nil {
		return nil, err
	}
	return response, nil
}

func (m *Messenger) MarkThreadRead(ctx context.Context, chatID string, threadID string) (*MessengerResponse, error) {
	response := &MessengerResponse{}

	if threadID == "" {
		return m.MarkAllRead(ctx, chatID)
	}

	if _, ok := m.allChats.Load(chatID); !ok {
		return nil, ErrChatNotFoundError
	}

	clock, err := m.persistence.latestThreadReadClock(chatID, threadID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if clock != 0 {
		err = m.markThreadRead(chatID, threadID, clock, true)
		if err != nil {
			return nil, err
		}
	}

	thread, err := m.persistence.ThreadWithSummaryByID(chatID, threadID)
	if err != nil {
		return nil, err
	}
	response.AddThread(thread)

	return response, nil
}

func (m *Messenger) MarkAllReadInCommunity(ctx context.Context, communityID string) (*MessengerResponse, error) {
	response := &MessengerResponse{}

	notifications, err := m.DismissAllActivityCenterNotificationsFromCommunity(ctx, communityID, m.GetCurrentTimeInMillis())
	if err != nil {
		return nil, err
	}
	response.AddActivityCenterNotifications(notifications)

	chatIDs, err := m.persistence.AllChatIDsByCommunity(nil, communityID)
	if err != nil {
		return nil, err
	}

	err = m.persistence.MarkAllReadMultiple(chatIDs)
	if err != nil {
		return nil, err
	}
	defer m.signalSession.SendSectionUnreadCountsChanged()

	threads, err := m.persistence.ThreadsByChatIDs(chatIDs)
	if err != nil {
		return nil, err
	}

	for _, thread := range threads {
		response.AddThread(thread)
	}

	for _, chatID := range chatIDs {
		chat, ok := m.allChats.Load(chatID)

		if ok {
			chat.UnviewedMessagesCount = 0
			chat.UnviewedMentionsCount = 0
			m.allChats.Store(chat.ID, chat)
			response.AddChat(chat)
		} else {
			err = fmt.Errorf("chat with chatID %s not found", logutils.TruncateWithDot(chatID))
		}
	}
	return response, err
}

func muteDeadline(variation requests.MutingVariation) time.Time {
	var MuteTill time.Time

	switch variation {
	case MuteTill1Min:
		MuteTill = time.Now().Add(MuteFor1MinDuration)
	case MuteFor15Min:
		MuteTill = time.Now().Add(MuteFor15MinsDuration)
	case MuteFor1Hr:
		MuteTill = time.Now().Add(MuteFor1HrsDuration)
	case MuteFor8Hr:
		MuteTill = time.Now().Add(MuteFor8HrsDuration)
	case MuteFor24Hr:
		MuteTill = time.Now().Add(MuteFor24HrsDuration)
	case MuteFor1Week:
		MuteTill = time.Now().Add(MuteFor1WeekDuration)
	default:
		MuteTill = time.Time{}
	}
	return MuteTill.Truncate(time.Second)
}

// MuteChat signals to the messenger that we don't want to be notified
// on new messages from this chat
func (m *Messenger) MuteChat(request *requests.MuteChat) (time.Time, error) {
	if request != nil && request.ThreadID != "" {
		return m.muteThread(request)
	}
	chat, ok := m.allChats.Load(request.ChatID)
	if !ok {
		// Only one to one chan be muted when it's not in the database
		publicKey, err := crypto.HexToPubkey(request.ChatID)
		if err != nil {
			return time.Time{}, err
		}

		// Create a one to one chat and set active to false
		chat = CreateOneToOneChat(request.ChatID, publicKey, m.getTimesource())
		chat.Active = false
		err = m.initChatSyncFields(chat)
		if err != nil {
			return time.Time{}, err
		}
		err = m.saveChat(chat)
		if err != nil {
			return time.Time{}, err
		}
	}

	var contact *contacts.Contact
	if chat.OneToOne() {
		contact, _ = m.allContacts.Load(request.ChatID)
	}

	MuteTill := muteDeadline(request.MutedType)
	err := m.saveChat(chat)
	if err != nil {
		return time.Time{}, err
	}

	muteTillTimeRemoveMs, err := time.Parse(time.RFC3339, MuteTill.Format(time.RFC3339))

	if err != nil {
		return time.Time{}, err
	}

	return m.muteChat(chat, contact, muteTillTimeRemoveMs)
}

func (m *Messenger) MuteChatV2(muteParams *requests.MuteChat) (time.Time, error) {
	return m.MuteChat(muteParams)
}

func (m *Messenger) muteChat(chat *Chat, contact *contacts.Contact, mutedTill time.Time) (time.Time, error) {
	err := m.persistence.MuteChat(chat.ID, mutedTill)
	if err != nil {
		return time.Time{}, err
	}
	defer m.signalSession.SendSectionUnreadCountsChanged()

	chat.Muted = true
	chat.MuteTill = mutedTill
	// TODO(samyoul) remove storing of an updated reference pointer?
	m.allChats.Store(chat.ID, chat)

	if contact != nil {
		err := m.syncContact(context.Background(), contact, m.dispatchMessage)
		if err != nil {
			return time.Time{}, err
		}
	}

	if !chat.MuteTill.IsZero() {
		err := m.reregisterForPushNotifications()
		if err != nil {
			return time.Time{}, err
		}
		return mutedTill, nil
	}

	return time.Time{}, m.reregisterForPushNotifications()
}

// UnmuteChat signals to the messenger that we want to be notified
// on new messages from this chat
func (m *Messenger) UnmuteChat(chatID string) error {
	chat, ok := m.allChats.Load(chatID)
	if !ok {
		return ErrChatNotFoundError
	}

	var contact *contacts.Contact
	if chat.OneToOne() {
		contact, _ = m.allContacts.Load(chatID)
	}

	return m.unmuteChat(chat, contact)
}

func (m *Messenger) unmuteChat(chat *Chat, contact *contacts.Contact) error {
	err := m.persistence.UnmuteChat(chat.ID)
	if err != nil {
		return err
	}
	defer m.signalSession.SendSectionUnreadCountsChanged()

	chat.Muted = false
	chat.MuteTill = time.Time{}
	// TODO(samyoul) remove storing of an updated reference pointer?
	m.allChats.Store(chat.ID, chat)

	if chat.CommunityChat() {
		community, err := m.communitiesManager.GetByIDString(chat.CommunityID)
		if err != nil {
			return err
		}

		err = m.communitiesManager.SetMuted(community.ID(), false)
		if err != nil {
			return err
		}
	}

	if contact != nil {
		err := m.syncContact(context.Background(), contact, m.dispatchMessage)
		if err != nil {
			return err
		}
	}
	return m.reregisterForPushNotifications()
}

func (m *Messenger) UpdateMessageOutgoingStatus(id, newOutgoingStatus string) error {
	return m.persistence.UpdateMessageOutgoingStatus(id, newOutgoingStatus)
}

// Identicon returns an identicon based on the input string
func Identicon(id string) (string, error) {
	return identicon.GenerateBase64(id)
}

// GenerateAlias name returns the generated name given a public key hex encoded prefixed with 0x
func GenerateAlias(id string) (string, error) {
	return alias.GenerateFromPublicKeyString(id)
}

// pullMessagesAndResponsesFromDB pulls all the messages and the one that have
// been replied to from the database
func (m *Messenger) pullMessagesAndResponsesFromDB(messages []*common.Message) ([]*common.Message, error) {
	var messageIDs []string
	requested := make(map[string]bool, len(messages))
	for _, message := range messages {
		messageIDs = append(messageIDs, message.ID)
		requested[message.ID] = true
		if len(message.ResponseTo) != 0 {
			messageIDs = append(messageIDs, message.ResponseTo)
		}
	}

	loaded, err := m.persistence.MessagesByIDs(messageIDs)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]bool)
	for _, message := range loaded {
		if requested[message.ID] && message.QuotedMessage != nil {
			targets[message.QuotedMessage.ID] = true
		}
	}
	result := loaded[:0]
	for _, message := range loaded {
		if requested[message.ID] || targets[message.ID] {
			result = append(result, message)
		}
	}
	return result, nil
}

func (m *Messenger) SignMessage(message string) ([]byte, error) {
	hash := crypto.TextHash([]byte(message))
	return crypto.Sign(hash, m.identity)
}

func (m *Messenger) CreateCommunityTokenDeploymentSignature(ctx context.Context, chainID uint64, addressFrom string, communityID string) ([]byte, error) {
	return m.communitiesManager.CreateCommunityTokenDeploymentSignature(ctx, chainID, addressFrom, communityID)
}

func (m *Messenger) GetTimesource() common.TimeSource {
	return m.getTimesource()
}

func (m *Messenger) getTimesource() common.TimeSource {
	return m.messaging
}

func (m *Messenger) GetCurrentTimeInMillis() uint64 {
	return m.getTimesource().GetCurrentTime()
}

// AddPushNotificationsServer adds a push notification server
func (m *Messenger) AddPushNotificationsServer(ctx context.Context, publicKey *ecdsa.PublicKey, serverType pushnotificationclient.ServerType) error {
	if m.pushNotificationClient == nil {
		return errors.New("push notification client not enabled")
	}
	return m.pushNotificationClient.AddPushNotificationsServer(publicKey, serverType)
}

// RemovePushNotificationServer removes a push notification server
func (m *Messenger) RemovePushNotificationServer(ctx context.Context, publicKey *ecdsa.PublicKey) error {
	if m.pushNotificationClient == nil {
		return errors.New("push notification client not enabled")
	}
	return m.pushNotificationClient.RemovePushNotificationServer(publicKey)
}

// UnregisterFromPushNotifications unregister from any server
func (m *Messenger) UnregisterFromPushNotifications(ctx context.Context) error {
	return m.pushNotificationClient.Unregister()
}

// DisableSendingPushNotifications signals the client not to send any push notification
func (m *Messenger) DisableSendingPushNotifications() error {
	if m.pushNotificationClient == nil {
		return errors.New("push notification client not enabled")
	}
	m.pushNotificationClient.DisableSending()
	return nil
}

// EnableSendingPushNotifications signals the client to send push notifications
func (m *Messenger) EnableSendingPushNotifications() error {
	if m.pushNotificationClient == nil {
		return errors.New("push notification client not enabled")
	}
	m.pushNotificationClient.EnableSending()
	return nil
}

func (m *Messenger) pushNotificationOptions() *pushnotificationclient.RegistrationOptions {
	var contactIDs []*ecdsa.PublicKey
	var mutedChatIDs []string
	var publicChatIDs []string
	var blockedChatIDs []string

	m.allContacts.Range(func(contactID string, contact *contacts.Contact) (shouldContinue bool) {
		if contact.Added() && !contact.Blocked {
			pk, err := contact.PublicKey()
			if err != nil {
				m.logger.Warn("could not parse contact public key")
				return true
			}
			contactIDs = append(contactIDs, pk)
		} else if contact.Blocked {
			blockedChatIDs = append(blockedChatIDs, contact.ID)
		}
		return true
	})

	m.allChats.Range(func(chatID string, chat *Chat) (shouldContinue bool) {
		if chat.Muted {
			mutedChatIDs = append(mutedChatIDs, chat.ID)
			return true
		}
		if chat.Active && (chat.Public() || chat.CommunityChat()) {
			publicChatIDs = append(publicChatIDs, chat.ID)
		}
		return true
	})

	return &pushnotificationclient.RegistrationOptions{
		ContactIDs:     contactIDs,
		MutedChatIDs:   mutedChatIDs,
		PublicChatIDs:  publicChatIDs,
		BlockedChatIDs: blockedChatIDs,
	}
}

// RegisterForPushNotification register deviceToken with any push notification server enabled
func (m *Messenger) RegisterForPushNotifications(ctx context.Context, deviceToken, apnTopic string, tokenType protobuf.PushNotificationRegistration_TokenType) error {
	if m.pushNotificationClient == nil {
		return errors.New("push notification client not enabled")
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()

	err := m.pushNotificationClient.Register(deviceToken, apnTopic, tokenType, m.pushNotificationOptions())
	if err != nil {
		m.logger.Error("failed to register for push notifications", zap.Error(err))
		return err
	}
	return nil
}

// RegisteredForPushNotifications returns whether we successfully registered with all the servers
func (m *Messenger) RegisteredForPushNotifications() (bool, error) {
	if m.pushNotificationClient == nil {
		return false, errors.New("no push notification client")
	}
	return m.pushNotificationClient.Registered()
}

// EnablePushNotificationsFromContactsOnly is used to indicate that we want to received push notifications only from contacts
func (m *Messenger) EnablePushNotificationsFromContactsOnly() error {
	if m.pushNotificationClient == nil {
		return errors.New("no push notification client")
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()

	return m.pushNotificationClient.EnablePushNotificationsFromContactsOnly(m.pushNotificationOptions())
}

// DisablePushNotificationsFromContactsOnly is used to indicate that we want to received push notifications from anyone
func (m *Messenger) DisablePushNotificationsFromContactsOnly() error {
	if m.pushNotificationClient == nil {
		return errors.New("no push notification client")
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()

	return m.pushNotificationClient.DisablePushNotificationsFromContactsOnly(m.pushNotificationOptions())
}

// EnablePushNotificationsBlockMentions is used to indicate that we dont want to received push notifications for mentions
func (m *Messenger) EnablePushNotificationsBlockMentions() error {
	if m.pushNotificationClient == nil {
		return errors.New("no push notification client")
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()

	return m.pushNotificationClient.EnablePushNotificationsBlockMentions(m.pushNotificationOptions())
}

// DisablePushNotificationsBlockMentions is used to indicate that we want to received push notifications for mentions
func (m *Messenger) DisablePushNotificationsBlockMentions() error {
	if m.pushNotificationClient == nil {
		return errors.New("no push notification client")
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()

	return m.pushNotificationClient.DisablePushNotificationsBlockMentions(m.pushNotificationOptions())
}

// GetPushNotificationsServers returns the servers used for push notifications
func (m *Messenger) GetPushNotificationsServers() ([]*pushnotificationclient.PushNotificationServer, error) {
	if m.pushNotificationClient == nil {
		return nil, errors.New("no push notification client")
	}
	return m.pushNotificationClient.GetServers()
}

func generateAliasAndIdenticon(pk string) (string, string, error) {
	identicon, err := identicon.GenerateBase64(pk)
	if err != nil {
		return "", "", err
	}

	name, err := alias.GenerateFromPublicKeyString(pk)
	if err != nil {
		return "", "", err
	}
	return name, identicon, nil

}

func (m *Messenger) encodeChatEntity(chat *Chat, message ChatEntity) ([]byte, error) {
	var encodedMessage []byte
	var err error
	l := m.logger.With(zap.String("site", "Send"), zap.String("chatID", chat.ID))

	switch chat.ChatType {
	case ChatTypeOneToOne:
		l.Debug("sending private message")
		message.SetMessageType(protobuf.MessageType_ONE_TO_ONE)
		encodedMessage, err = proto.Marshal(message.GetProtobuf())
		if err != nil {
			return nil, err
		}

	case ChatTypePublic, ChatTypeProfile:
		l.Debug("sending public message", zap.String("chatName", chat.Name))
		message.SetMessageType(protobuf.MessageType_PUBLIC_GROUP)
		encodedMessage, err = proto.Marshal(message.GetProtobuf())
		if err != nil {
			return nil, err
		}

	case ChatTypeCommunityChat:
		l.Debug("sending community chat message", zap.String("chatName", chat.Name))
		message.SetMessageType(protobuf.MessageType_COMMUNITY_CHAT)
		encodedMessage, err = proto.Marshal(message.GetProtobuf())
		if err != nil {
			return nil, err
		}

	case ChatTypePrivateGroupChat:
		message.SetMessageType(protobuf.MessageType_PRIVATE_GROUP)
		l.Debug("sending group message", zap.String("chatName", chat.Name))
		if !message.WrapGroupMessage() {
			encodedMessage, err = proto.Marshal(message.GetProtobuf())
			if err != nil {
				return nil, err
			}
		} else {

			group, err := newProtocolGroupFromChat(chat)
			if err != nil {
				return nil, err
			}

			// NOTE(cammellos): Disabling for now since the optimiziation is not
			// applicable anymore after we changed group rules to allow
			// anyone to change group details
			encodedMessage, err = encodeMembershipUpdate(group, message)
			if err != nil {
				return nil, err
			}
		}

	default:
		return nil, errors.New("chat type not supported")
	}

	return encodedMessage, nil
}

func (m *Messenger) getSettings() (settings.Settings, error) {
	sDB, err := accounts.NewDB(m.database)
	if err != nil {
		return settings.Settings{}, err
	}
	return sDB.GetSettings()
}

func (m *Messenger) getEnsUsernameDetails() (result []*ensservice.UsernameDetail, err error) {
	db := ensservice.NewEnsDatabase(m.database)
	return db.GetEnsUsernames(nil)
}

func ToVerificationRequest(message *protobuf.SyncVerificationRequest) *verification.Request {
	return &verification.Request{
		From:          message.From,
		To:            message.To,
		Challenge:     message.Challenge,
		Response:      message.Response,
		RequestedAt:   message.RequestedAt,
		RepliedAt:     message.RepliedAt,
		RequestStatus: verification.RequestStatus(message.VerificationStatus),
	}
}

func (m *Messenger) HandleSyncVerificationRequest(ctx context.Context, state *ReceivedMessageState, message *protobuf.SyncVerificationRequest, statusMessage *common.StatusMessage) error {
	verificationRequest := ToVerificationRequest(message)

	err := m.verificationDatabase.SaveVerificationRequest(verificationRequest)
	if err != nil {
		return err
	}

	myPubKey := hexutil.Encode(crypto.FromECDSAPub(&m.identity.PublicKey))

	state.AllVerificationRequests = append(state.AllVerificationRequests, verificationRequest)

	if message.From == myPubKey { // Verification requests we sent
		contact, ok := m.allContacts.Load(message.To)
		if !ok {
			m.logger.Info("contact not found")
			return nil
		}

		contact.VerificationStatus = contacts.VerificationStatus(message.VerificationStatus)
		if err := m.persistence.SaveContact(contact, nil); err != nil {
			return err
		}

		m.allContacts.Store(contact.ID, contact)
		state.ModifiedContacts.Store(contact.ID, true)

		// TODO: create activity center notif

	}
	// else { // Verification requests we received
	// // TODO: activity center notif
	//}

	return nil
}

func (m *Messenger) ImageServerURL() string {
	return m.httpServer.MakeImageServerURL()
}

func (m *Messenger) myHexIdentity() string {
	return crypto.PubkeyToHex(&m.identity.PublicKey)
}

func (m *Messenger) GetMentionsManager() *MentionManager {
	return m.mentionsManager
}

func (m *Messenger) getOtherMessagesInAlbum(message *common.Message, chatID string) ([]*common.Message, error) {
	var connectedMessages []*common.Message
	// In case of Image messages, we need to delete all the images in the album
	if message.ContentType == protobuf.ChatMessage_IMAGE {
		image := message.GetImage()
		if image != nil && image.AlbumId != "" {
			messagesInTheAlbum, err := m.persistence.albumMessages(chatID, image.GetAlbumId())
			if err != nil {
				return nil, err
			}
			connectedMessages = append(connectedMessages, messagesInTheAlbum...)
			return connectedMessages, nil
		}
	}
	return append(connectedMessages, message), nil
}

func (m *Messenger) withChatClock(callback func(string, uint64) error) error {
	clock, chat := m.getLastClockWithRelatedChat()
	err := callback(chat.ID, clock)
	if err != nil {
		return err
	}
	chat.LastClockValue = clock
	return m.saveChat(chat)
}

func (m *Messenger) syncDeleteForMeMessage(ctx context.Context, rawMessageDispatcher RawMessageHandler) error {
	deleteForMes, err := m.persistence.GetDeleteForMeMessages()
	if err != nil {
		return err
	}

	return m.withChatClock(func(chatID string, _ uint64) error {
		for _, deleteForMe := range deleteForMes {
			encodedMessage, err2 := proto.Marshal(deleteForMe)
			if err2 != nil {
				return err2
			}
			rawMessage := common.RawMessage{
				LocalChatID: chatID,
				Payload:     encodedMessage,
				MessageType: protobuf.ApplicationMetadataMessage_SYNC_DELETE_FOR_ME_MESSAGE,
				ResendType:  common.ResendTypeDataSync,
			}
			_, err2 = rawMessageDispatcher(ctx, rawMessage)
			if err2 != nil {
				return err2
			}
		}
		return nil
	})
}

func (m *Messenger) GetDeleteForMeMessages() ([]*protobuf.SyncDeleteForMeMessage, error) {
	return m.persistence.GetDeleteForMeMessages()
}

func (m *Messenger) FindStatusMessageIDForBridgeMessageID(bridgeMessageID string) (string, error) {
	return m.persistence.FindStatusMessageIDForBridgeMessageID(bridgeMessageID)
}

func (m *Messenger) Messaging() *messaging.API {
	return m.messaging
}

func (m *Messenger) GetDownloadedMessageArchiveIDs(communityID cryptotypes.HexBytes) ([]string, error) {
	return m.archiveManager.GetDownloadedMessageArchiveIDs(communityID)
}

func (m *Messenger) GetMessageArchiveIDsToImport(communityID cryptotypes.HexBytes) ([]string, error) {
	return m.archiveManager.GetMessageArchiveIDsToImport(communityID)
}

func (m *Messenger) UpdateMessageArchiveInterval(duration time.Duration) (time.Duration, error) {
	messageArchiveInterval = duration
	return duration, nil
}
