package backend

import (
	"context"
	"crypto/ecdsa"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/afex/hystrix-go/hystrix"
	"github.com/imdario/mergo"
	"github.com/pkg/errors"
	"github.com/status-im/extkeys"
	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/common/hexutil"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	signercore "github.com/ethereum/go-ethereum/signer/core/apitypes"

	accsmanagement "github.com/status-im/status-go/internal/accounts-management"
	"github.com/status-im/status-go/internal/accounts-management/common"
	generator "github.com/status-im/status-go/internal/accounts-management/generator"
	"github.com/status-im/status-go/internal/accounts-management/keystore/envelope"
	accsmanagementtypes "github.com/status-im/status-go/internal/accounts-management/types"
	"github.com/status-im/status-go/internal/connection"
	"github.com/status-im/status-go/internal/crypto"
	types "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/db/dbsetup"
	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	multiacccommon "github.com/status-im/status-go/internal/db/multiaccounts/common"
	settings "github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/db/sqlite"
	"github.com/status-im/status-go/internal/db/walletdb"
	"github.com/status-im/status-go/internal/images"
	"github.com/status-im/status-go/internal/instrumentation/trace"
	"github.com/status-im/status-go/internal/ipfs"
	logutils "github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/metrics"
	"github.com/status-im/status-go/internal/nodecfg"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/platform"
	"github.com/status-im/status-go/internal/protocol"
	"github.com/status-im/status-go/internal/protocol/communities"
	identityutils "github.com/status-im/status-go/internal/protocol/identity"
	"github.com/status-im/status-go/internal/protocol/identity/colorhash"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/internal/traffic"
	"github.com/status-im/status-go/internal/transactions"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/backend/node"
	nodeadapters "github.com/status-im/status-go/pkg/backend/node/adapters"
	"github.com/status-im/status-go/pkg/sentry"
	"github.com/status-im/status-go/pkg/services/ens"
	"github.com/status-im/status-go/pkg/services/ext"
	"github.com/status-im/status-go/pkg/services/media"
	"github.com/status-im/status-go/pkg/services/networks"
	"github.com/status-im/status-go/pkg/services/pairing/statecontrol"
	"github.com/status-im/status-go/pkg/services/personal"
	"github.com/status-im/status-go/pkg/services/typeddata"
	"github.com/status-im/status-go/pkg/services/wallet"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
	"github.com/status-im/status-go/pkg/version"
)

var (
	// ErrDBNotAvailable is returned if a method is called before the DB is available for usage
	ErrDBNotAvailable = errors.New("DB is unavailable")
	newAccountsDB     = accounts.NewDB
)

type LoginParams struct {
	ChatAddress    types.Address                `json:"chatAddress"`
	Password       string                       `json:"password"`
	MainAccount    types.Address                `json:"mainAccount"` // TODO: remove this field
	MultiAccount   *multiaccounts.Account       `json:"multiAccount"`
	ProfileKeypair *accsmanagementtypes.Keypair `json:"-"`
}

// StatusBackend implements the Status.im service over go-ethereum
type StatusBackend struct {
	mu sync.Mutex
	// rootDataDir is the same for all networks.
	rootDataDir string
	appDB       *sql.DB
	walletDB    *sql.DB
	config      *params.NodeConfig

	statusNode               *node.StatusNode
	signer                   communities.MessageSigner
	multiaccountsDB          *multiaccounts.Database
	account                  *multiaccounts.Account
	accountsManager          *accsmanagement.AccountsManager
	connectionState          connection.State
	transactor               *transactions.Transactor
	LocalPairingStateManager *statecontrol.ProcessStateManager
	prometheusMetrics        *metrics.Server
	pprof                    pprofServer
	memRelease               *memoryReleaser
	sentryDSN                string
	messagingBackend         string

	logger            *zap.Logger
	preLoginLogConfig *logutils.PreLoginLogConfig

	secretCache profileSecretCache

	reEncryptionMu sync.Mutex
	// creationMu serializes profile creation, so its first-profile check sees every earlier creation finished.
	creationMu sync.Mutex

	loginState loginStateTracker
	// multiaccountsDBHandle mirrors multiaccountsDB for LoginState, which never takes mu.
	multiaccountsDBHandle atomic.Pointer[multiaccounts.Database]
	// statusNodeHandle mirrors statusNode for StatusNode, which callers use without mu
	// while a logged out session's teardown replaces the node.
	statusNodeHandle atomic.Pointer[node.StatusNode]
	// pendingMediaServerOptions keeps the media server options set while there is no
	// node, for the next node. Guarded by mu.
	pendingMediaServerOptions *node.MediaServerOptions

	shutdownTasks []func() error
}

// dbCredentials carries the resolved sqlcipher credentials for opening the profile databases.
type dbCredentials struct {
	secret    string
	kdfIter   int
	fallbacks []dbFallbackCredential
}

// openDBWithCredsFallback opens a database with the resolved secret, retrying with the fallback credentials (when present)
// so a crash mid-migration/rekey never locks the user out. The secret that succeeded is recorded for login-time repair.
// The primary error is reported if all attempts fail.
func (b *StatusBackend) openDBWithCredsFallback(dbName string, creds dbCredentials, open func(secret string, kdfIter int) (*sql.DB, error)) (*sql.DB, error) {
	db, err := open(creds.secret, creds.kdfIter)
	if err == nil {
		b.recordDBOpenSecret(dbName, creds.secret)
		return db, nil
	}

	for _, fallback := range creds.fallbacks {
		if fallback.secret == "" || fallback.secret == creds.secret {
			continue
		}
		fallbackDB, fallbackErr := open(fallback.secret, fallback.kdfIter)
		if fallbackErr == nil {
			b.logger.Warn("database opened with fallback credentials after failed primary open; encryption-scheme migration/rekey was likely interrupted",
				zap.String("db", dbName))
			b.recordDBOpenSecret(dbName, fallback.secret)
			return fallbackDB, nil
		}
	}

	return nil, err
}

// NewStatusBackend create a new StatusBackend instance
func NewStatusBackend(logger *zap.Logger) *StatusBackend {
	logger = logger.Named("StatusBackend")
	backend := &StatusBackend{
		logger:            logger,
		preLoginLogConfig: logutils.NewPreLoginLogConfig(),
		shutdownTasks:     []func() error{},
		memRelease:        newMemoryReleaser(),
	}
	if err := backend.initialize(); err != nil {
		logger.Error("failed to initialize backend", zap.Error(err))
		panic(err)
	}

	logger.Info("Status backend initialized",
		zap.String("backend geth version", version.Version()),
		zap.String("commit", version.GitCommit()),
		zap.String("IpfsGatewayURL", ipfs.GatewayURL))

	if platform.IsMobilePlatform() {
		// A limit below the working set (~350-620MB while syncing a large
		// community) forces the GC into permanent maximum-aggression mode;
		// 500MB keeps an OOM guard while leaving the GC headroom for the
		// common case.
		debug.SetMemoryLimit(500 * 1024 * 1024) // 500MB
	}

	return backend
}

func (b *StatusBackend) PreLoginLog() *logutils.PreLoginLogConfig {
	return b.preLoginLogConfig
}

func (b *StatusBackend) initialize() error {
	if err := b.initializeNode(nil); err != nil {
		return err
	}
	b.LocalPairingStateManager = new(statecontrol.ProcessStateManager)
	b.LocalPairingStateManager.SetPairing(false)
	b.LocalPairingStateManager.SetMessageSyncEnabled(false)
	return nil
}

// initializeNode creates the node, accounts manager, transactor and signer. setUp, when
// set, prepares the new node before StatusNode returns it.
func (b *StatusBackend) initializeNode(setUp func(*node.StatusNode, *accsmanagement.AccountsManager) error) error {
	accountsManager, err := accsmanagement.NewAccountsManager(b.logger)
	if err != nil {
		b.logger.Error("failed to create new *AccountsManager instance", zap.Error(err))
		return err
	}

	transactor := transactions.NewTransactor()
	personalService := personal.New()
	statusNode := node.New(transactor, accountsManager, b.logger)
	statusNode.SetMultiaccountsDB(b.multiaccountsDB)
	if o := b.pendingMediaServerOptions; o != nil {
		statusNode.SetMediaServerOptions(o.Address, o.EnableTLS, o.AdvertizeHost, o.AdvertizePort)
	}
	if setUp != nil {
		if err := setUp(statusNode, accountsManager); err != nil {
			return err
		}
	}
	b.pendingMediaServerOptions = nil

	b.setStatusNode(statusNode)
	b.accountsManager = accountsManager
	b.transactor = transactor
	b.signer = personalService
	return nil
}

func (b *StatusBackend) setStatusNode(n *node.StatusNode) {
	b.statusNode = n
	b.statusNodeHandle.Store(n)
}

// StatusNode returns reference to node manager
func (b *StatusBackend) StatusNode() *node.StatusNode {
	return b.statusNodeHandle.Load()
}

// SetMediaServerOptions sets the current node's media server options, restarting its
// media server. It holds b.mu, so a logged out login's teardown, which hands the media
// server setup over to the next node, applies them to that node. With no node, the next
// node gets them.
func (b *StatusBackend) SetMediaServerOptions(address *string, enableTLS *bool, advertizeHost string, advertizePort int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.statusNode == nil {
		b.pendingMediaServerOptions = &node.MediaServerOptions{Address: address, EnableTLS: enableTLS, AdvertizeHost: advertizeHost, AdvertizePort: advertizePort}
		return
	}
	b.statusNode.SetMediaServerOptions(address, enableTLS, advertizeHost, advertizePort)
}

// AccountsManager returns reference to accounts manager
func (b *StatusBackend) AccountsManager() *accsmanagement.AccountsManager {
	return b.accountsManager
}

// Transactor returns reference to a status transactor
func (b *StatusBackend) Transactor() *transactions.Transactor {
	return b.transactor
}

func (b *StatusBackend) MessageSigner() communities.MessageSigner {
	return b.signer
}

// IsNodeRunning confirm that node is running
func (b *StatusBackend) IsNodeRunning() bool {
	return b.statusNode.IsRunning()
}

// StartNode start Status node, fails if node is already started
func (b *StatusBackend) StartNode(config *params.NodeConfig) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.startNode(config); err != nil {
		signal.SendNodeCrashed(err)
		return err
	}

	// Set initial connection state
	b.statusNode.ConnectionChanged(b.connectionState)

	return nil
}

// ConnectionChange handles network state changes logic.
func (b *StatusBackend) ConnectionChange(typ string, expensive bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	state := connection.State{
		Type:      connection.NewType(typ),
		Expensive: expensive,
	}
	if typ == connection.None {
		state.Offline = true
	}

	b.logger.Info("Network state change", zap.Stringer("old", b.connectionState), zap.Stringer("new", state))

	if b.connectionState.Offline && !state.Offline {
		//  flush hystrix if we are going again online, since it doesn't behave
		// well when offline
		hystrix.Flush()
	}

	b.connectionState = state
	b.statusNode.ConnectionChanged(state)
}

func (b *StatusBackend) UpdateRootDataDir(datadir string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rootDataDir = datadir
	b.accountsManager.SetRootDataDir(datadir)
}

func (b *StatusBackend) GetMultiaccountDB() *multiaccounts.Database {
	return b.multiaccountsDB
}

func (b *StatusBackend) OpenAccounts() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB != nil {
		return nil
	}
	db, err := multiaccounts.InitializeDB(filepath.Join(b.rootDataDir, "accounts.sql"))
	if err != nil {
		b.logger.Error("failed to initialize accounts db", zap.Error(err))
		return err
	}
	b.multiaccountsDB = db
	b.multiaccountsDBHandle.Store(db)

	// Probably we should iron out a bit better how to create/dispose of the status-service
	b.statusNode.SetMultiaccountsDB(db)

	err = b.statusNode.StartMediaServerWithoutDB()
	if err != nil {
		b.logger.Error("failed to start media server without app db", zap.Error(err))
		return err
	}

	return nil
}

// CloseAccounts closes the multiaccounts database.
//
// OpenAccounts opens the database once and returns early afterwards, so a host that
// changes rootDataDir without restarting keeps being served the first directory's
// accounts while the keystore root has already moved. Closing detaches the database from
// the node and releases the file; the next OpenAccounts then reads the directory that
// UpdateRootDataDir set. Existing callers are unaffected: they never close it.
func (b *StatusBackend) CloseAccounts() error {
	// Waits for an in-flight profile creation, which uses the database throughout.
	b.creationMu.Lock()
	defer b.creationMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()

	// Closing the database under a live profile would leave the multiaccounts RPC
	// service with a handle to a closed database, and reopening it elsewhere does not
	// repair that handle. The intended call order is Logout, CloseAccounts,
	// InitializeApplication.
	if b.account != nil {
		return errors.New("cannot close accounts while a profile is active")
	}
	if b.statusNode != nil && b.statusNode.IsRunning() {
		return errors.New("cannot close accounts while the node is running")
	}
	if b.multiaccountsDB == nil {
		return nil
	}
	db := b.multiaccountsDB
	b.multiaccountsDB = nil
	b.multiaccountsDBHandle.Store(nil)
	if b.statusNode != nil {
		b.statusNode.SetMultiaccountsDB(nil)
	}
	return db.Close()
}

func (b *StatusBackend) GetAccounts() ([]multiaccounts.Account, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return nil, errors.New("accounts db wasn't initialized")
	}
	return b.multiaccountsDB.GetAccounts()
}

func (b *StatusBackend) AcceptTerms() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return errors.New("accounts db wasn't initialized")
	}

	accounts, err := b.multiaccountsDB.GetAccounts()
	if err != nil {
		return err
	}
	if len(accounts) == 0 {
		return errors.New("accounts is empty")
	}

	return b.multiaccountsDB.UpdateHasAcceptedTerms(accounts[0].KeyUID, true)
}

func (b *StatusBackend) StartPrometheusMetricsServer(address string) error {
	if b.prometheusMetrics != nil {
		return nil
	}
	b.prometheusMetrics = metrics.NewMetricsServer(address)
	go b.prometheusMetrics.Listen()
	return nil
}

func (b *StatusBackend) getAccountByKeyUID(keyUID string) (*multiaccounts.Account, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return nil, errors.New("accounts db wasn't initialized")
	}
	as, err := b.multiaccountsDB.GetAccounts()
	if err != nil {
		return nil, err
	}
	for _, acc := range as {
		if acc.KeyUID == keyUID {
			for k, v := range acc.Images {
				acc.Images[k].LocalURL = b.statusNode.MediaServer().MakeAccountImageURL(acc.KeyUID, v.Name, v.Clock)
			}
			return &acc, nil
		}
	}
	return nil, fmt.Errorf("account with keyUID %s not found", logutils.TruncateWithDot(keyUID))
}

func (b *StatusBackend) SaveAccount(account multiaccounts.Account) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return errors.New("accounts db wasn't initialized")
	}
	return b.multiaccountsDB.SaveAccount(account)
}

func (b *StatusBackend) DeleteMultiaccount(keyUID string, keyStoreDir string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return errors.New("accounts db wasn't initialized")
	}

	err := b.multiaccountsDB.DeleteAccount(keyUID)
	if err != nil {
		return err
	}

	appDbPath, err := b.getAppDBPath(keyUID)
	if err != nil {
		return err
	}

	walletDbPath, err := b.getWalletDBPath(keyUID)
	if err != nil {
		return err
	}

	dbFiles := []string{
		filepath.Join(b.rootDataDir, fmt.Sprintf("app-%x.sql", keyUID)),
		filepath.Join(b.rootDataDir, fmt.Sprintf("app-%x.sql-shm", keyUID)),
		filepath.Join(b.rootDataDir, fmt.Sprintf("app-%x.sql-wal", keyUID)),
		filepath.Join(b.rootDataDir, fmt.Sprintf("%s.db", keyUID)),
		filepath.Join(b.rootDataDir, fmt.Sprintf("%s.db-shm", keyUID)),
		filepath.Join(b.rootDataDir, fmt.Sprintf("%s.db-wal", keyUID)),
		appDbPath,
		appDbPath + "-shm",
		appDbPath + "-wal",
		walletDbPath,
		walletDbPath + "-shm",
		walletDbPath + "-wal",
	}
	for _, path := range dbFiles {
		if _, err := os.Stat(path); err == nil {
			err = os.Remove(path)
			if err != nil {
				return err
			}
		}
	}

	if err := envelope.Remove(b.rootDataDir, keyUID); err != nil {
		return err
	}

	if b.account != nil && b.account.KeyUID == keyUID {
		// reset active account
		b.account = nil
		b.clearProfileSecretCache()
	}

	return os.RemoveAll(keyStoreDir)
}

func (b *StatusBackend) runDBFileMigrations(account multiaccounts.Account, password string) (string, error) {
	// Migrate file path to fix issue https://github.com/status-im/status-go/issues/2027
	unsupportedPath := filepath.Join(b.rootDataDir, fmt.Sprintf("app-%x.sql", account.KeyUID))
	v3Path := filepath.Join(b.rootDataDir, fmt.Sprintf("%s.db", account.KeyUID))
	v4Path, err := b.getAppDBPath(account.KeyUID)
	if err != nil {
		return "", err
	}

	_, err = os.Stat(unsupportedPath)
	if err == nil {
		err := os.Rename(unsupportedPath, v3Path)
		if err != nil {
			return "", err
		}

		// rename journals as well, but ignore errors
		_ = os.Rename(unsupportedPath+"-shm", v3Path+"-shm")
		_ = os.Rename(unsupportedPath+"-wal", v3Path+"-wal")
	}

	if _, err = os.Stat(v3Path); err == nil {
		if err := appdatabase.MigrateV3ToV4(v3Path, v4Path, password, account.KDFIterations, signal.SendReEncryptionStarted, signal.SendReEncryptionFinished); err != nil {
			_ = os.Remove(v4Path)
			_ = os.Remove(v4Path + "-shm")
			_ = os.Remove(v4Path + "-wal")
			return "", errors.New("Failed to migrate v3 db to v4: " + err.Error())
		}
		_ = os.Remove(v3Path)
		_ = os.Remove(v3Path + "-shm")
		_ = os.Remove(v3Path + "-wal")
	}

	return v4Path, nil
}

// dbsOpeningHook, when set (tests only), runs in ensureDBsOpened once the profile secret
// is resolved, before the databases are opened.
var dbsOpeningHook func()

func (b *StatusBackend) ensureDBsOpened(account multiaccounts.Account, password string) (err error) {
	resolved, err := b.resolveProfileSecret(account.KeyUID, password, account.KDFIterations)
	if err != nil {
		return err
	}
	if dbsOpeningHook != nil {
		dbsOpeningHook()
	}
	creds := dbCredentials{secret: resolved.secret, kdfIter: resolved.dbKdfIter, fallbacks: resolved.fallbacks}

	b.mu.Lock()
	dbsUnset := b.walletDB == nil && b.appDB == nil
	b.mu.Unlock()
	if dbsUnset {
		b.setSecretResolverForProfile(account.KeyUID, account.KDFIterations)

		appDBPath, pathErr := b.getAppDBPath(account.KeyUID)
		if pathErr == nil {
			walletDBPath, walletPathErr := b.getWalletDBPath(account.KeyUID)
			legacyAppDBPath := filepath.Join(b.rootDataDir, fmt.Sprintf("%s.db", account.KeyUID))
			unsupportedAppDBPath := filepath.Join(b.rootDataDir, fmt.Sprintf("app-%x.sql", account.KeyUID))
			if walletPathErr == nil && fileExists(walletDBPath) && fileExists(appDBPath) &&
				!fileExists(legacyAppDBPath) && !fileExists(unsupportedAppDBPath) {
				return b.ensureEstablishedDBsOpened(account, creds, appDBPath, walletDBPath)
			}
		}
	}

	return b.ensureDBsOpenedSequential(account, creds)
}

func (b *StatusBackend) ensureEstablishedDBsOpened(account multiaccounts.Account, creds dbCredentials, appDBPath, walletDBPath string) (err error) {
	b.mu.Lock()
	if b.walletDB != nil || b.appDB != nil {
		b.mu.Unlock()
		return b.ensureDBsOpenedSequential(account, creds)
	}
	defer b.mu.Unlock()

	walletResultCh := make(chan struct {
		db  *sql.DB
		err error
	}, 1)
	appResultCh := make(chan struct {
		db  *sql.DB
		err error
	}, 1)
	go func() {
		defer panics.LogOnPanic()
		db, openErr := b.openDBWithCredsFallback("wallet", creds, func(secret string, kdfIter int) (*sql.DB, error) {
			return walletdb.OpenDB(walletDBPath, secret, kdfIter)
		})
		walletResultCh <- struct {
			db  *sql.DB
			err error
		}{db: db, err: openErr}
	}()
	go func() {
		defer panics.LogOnPanic()
		db, openErr := b.openDBWithCredsFallback("app", creds, func(secret string, kdfIter int) (*sql.DB, error) {
			return appdatabase.OpenDB(appDBPath, secret, kdfIter)
		})
		appResultCh <- struct {
			db  *sql.DB
			err error
		}{db: db, err: openErr}
	}()

	walletResult := <-walletResultCh
	appResult := <-appResultCh
	if walletResult.err != nil {
		if appResult.db != nil {
			_ = appResult.db.Close()
		}
		return walletResult.err
	}
	if appResult.err != nil {
		_ = walletResult.db.Close()
		return appResult.err
	}

	if err = walletdb.MigrateDB(walletResult.db); err != nil {
		_ = walletResult.db.Close()
		_ = appResult.db.Close()
		return err
	}
	appdatabase.CurrentAppDBKeyUID = account.KeyUID
	if err = appdatabase.MigrateDB(appResult.db); err != nil {
		_ = walletResult.db.Close()
		_ = appResult.db.Close()
		return err
	}
	accountsDB, err := newAccountsDB(appResult.db)
	if err != nil {
		_ = walletResult.db.Close()
		_ = appResult.db.Close()
		return err
	}
	b.walletDB = walletResult.db
	b.appDB = appResult.db
	b.statusNode.SetWalletDB(b.walletDB)
	b.statusNode.SetAppDB(b.appDB)
	b.accountsManager.SetPersistence(accountsDB)

	return nil
}

func (b *StatusBackend) ensureDBsOpenedSequential(account multiaccounts.Account, creds dbCredentials) (err error) {
	// After wallet DB initial migration, the tables moved to wallet DB are removed from appDB
	// so better migrate wallet DB first to avoid removal if wallet DB migration fails
	if err = b.ensureWalletDBOpened(account, creds); err != nil {
		return err
	}

	if err = b.ensureAppDBOpened(account, creds); err != nil {
		return err
	}

	return nil
}

func (b *StatusBackend) ensureAppDBOpened(account multiaccounts.Account, creds dbCredentials) (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.appDB != nil {
		return nil
	}
	if len(b.rootDataDir) == 0 {
		return errors.New("root datadir wasn't provided")
	}

	account.KDFIterations = creds.kdfIter
	dbFilePath, err := b.runDBFileMigrations(account, creds.secret)
	if err != nil {
		return errors.New("Failed to migrate db file: " + err.Error())
	}

	appdatabase.CurrentAppDBKeyUID = account.KeyUID
	b.appDB, err = b.openDBWithCredsFallback("app", creds, func(secret string, kdfIter int) (*sql.DB, error) {
		return appdatabase.InitializeDB(dbFilePath, secret, kdfIter)
	})
	if err != nil {
		b.logger.Error("failed to initialize db", zap.Error(err))
		return err
	}

	b.statusNode.SetAppDB(b.appDB)

	accountsDB, err := accounts.NewDB(b.appDB)
	if err != nil {
		b.logger.Error("failed to create new *Database instance", zap.Error(err))
		return
	}
	b.accountsManager.SetPersistence(accountsDB)

	return nil
}

func fileExists(path string) bool {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return false
	}

	return true
}

func (b *StatusBackend) walletDBExists(keyUID string) bool {
	path, err := b.getWalletDBPath(keyUID)
	if err != nil {
		return false
	}

	return fileExists(path)
}

func (b *StatusBackend) appDBExists(keyUID string) bool {
	path, err := b.getAppDBPath(keyUID)
	if err != nil {
		return false
	}

	return fileExists(path)
}

func (b *StatusBackend) ensureWalletDBOpened(account multiaccounts.Account, creds dbCredentials) (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.walletDB != nil {
		return nil
	}

	dbWalletPath, err := b.getWalletDBPath(account.KeyUID)
	if err != nil {
		return err
	}

	b.walletDB, err = b.openDBWithCredsFallback("wallet", creds, func(secret string, kdfIter int) (*sql.DB, error) {
		return walletdb.InitializeDB(dbWalletPath, secret, kdfIter)
	})
	if err != nil {
		b.logger.Error("failed to initialize wallet db", zap.Error(err))
		return err
	}
	b.statusNode.SetWalletDB(b.walletDB)
	return nil
}

func (b *StatusBackend) SetupLogSettings() error {
	_ = logutils.ZapLogger().Sync()
	return logutils.OverrideRootLoggerWithConfig(b.config.ProfileLogSettings())
}

// StartNodeWithKey runs the login request accepted as acceptedSeq, or, with 0, a login
// never accepted (see AcceptLoginRequest). The other login entry points take it too.
//
// Deprecated: Use StartNodeWithAccount instead.
func (b *StatusBackend) StartNodeWithKey(acceptedSeq uint64, acc multiaccounts.Account, password string, keyHex string, nodecfg *params.NodeConfig) error {
	seq, err := b.loginStarted(acceptedSeq, nil)
	if err != nil {
		return err
	}
	if acc.KDFIterations == 0 {
		kdfIterations, err := b.multiaccountsDB.GetAccountKDFIterationsNumber(acc.KeyUID)
		if err != nil {
			return b.LoginFailed(seq, err)
		}

		acc.KDFIterations = kdfIterations
	}

	chatKey, err := ethcrypto.HexToECDSA(keyHex)
	if err != nil {
		return b.LoginFailed(seq, err)
	}

	err = b.startNodeWithAccount(acc, password, nodecfg, chatKey)
	if err != nil {
		b.stopFailedLoginNode(seq)
	}
	// get logged in
	if b.LocalPairingStateManager.IsPairing() {
		b.pairingLoginFinished(seq, err, nil)
		return nil
	}
	return b.loggedIn(seq, acc.KeyUID, err, nil)
}

func (b *StatusBackend) OverwriteNodeConfigValues(conf *params.NodeConfig, n *params.NodeConfig) (*params.NodeConfig, error) {
	savedEFPBaseURL := ""
	if conf != nil {
		savedEFPBaseURL = conf.WalletConfig.EFPBaseURL
	}

	if err := mergo.Merge(conf, n, mergo.WithOverride); err != nil {
		return nil, err
	}

	if n.WalletConfig.EFPBaseURL == "" && savedEFPBaseURL != "" {
		conf.WalletConfig.EFPBaseURL = savedEFPBaseURL
	}

	conf.Networks = n.Networks

	if err := b.saveNodeConfig(conf); err != nil {
		return nil, err
	}

	return conf, nil
}

func (b *StatusBackend) updateAccountColorHashAndColorID(keyUID string, accountsDB *accounts.Database) (*multiaccounts.Account, error) {
	multiAccount, err := b.getAccountByKeyUID(keyUID)
	if err != nil {
		return nil, err
	}
	if multiAccount.ColorHash == nil {
		keypair, err := accountsDB.GetKeypairByKeyUID(keyUID)
		if err != nil {
			return nil, err
		}
		chatAcc := keypair.GetChatAccount()
		if chatAcc == nil {
			return nil, errors.New("chat account not found")
		}
		if err = EnrichMultiAccountByPublicKey(multiAccount, chatAcc.PublicKey); err != nil {
			return nil, err
		}
		if err = b.multiaccountsDB.UpdateAccount(*multiAccount); err != nil {
			return nil, err
		}
	}
	return multiAccount, nil
}

func (b *StatusBackend) overrideNetworks(conf *params.NodeConfig, walletConfig *params.WalletConfig, thirdpartyServicesEnabled bool) {
	conf.Networks = networks.BuildDefaultNetworks(walletConfig, thirdpartyServicesEnabled)
}

func (b *StatusBackend) LoginAccount(acceptedSeq uint64, request *requests.Login) error {
	seq, err := b.loginStarted(acceptedSeq, nil)
	if err != nil {
		return err
	}
	err = b.loginAccount(request)
	if err != nil {
		b.stopFailedLoginNode(seq)
		b.clearProfileSecretCache()
	}
	if b.LocalPairingStateManager.IsPairing() {
		b.pairingLoginFinished(seq, err, nil)
		return nil
	}
	err = b.loggedIn(seq, request.KeyUID, err, nil)
	if errors.Is(err, ErrLoginCancelled) {
		b.logger.Info("login cancelled by a logout while it ran", zap.Uint64("seq", seq))
		return err
	}
	if err != nil {
		return errors.Wrap(err, "failed to send LoggedIn signal")
	}

	return nil
}

func (b *StatusBackend) loginAccount(request *requests.Login) error {
	if err := request.Validate(); err != nil {
		return err
	}

	if request.DEK != "" {
		if err := b.prepareDEKLogin(request); err != nil {
			return err
		}
	}

	if request.Mnemonic != "" {
		generatedAccount, generatedAccountInfo, err := b.generateAccount(request.Mnemonic)
		if err != nil {
			return errors.Wrap(err, "failed to generate account info")
		}

		if generatedAccountInfo.KeyUID != request.KeyUID {
			return errors.New("mnemonic does not match this account")
		}

		_, generatedDerivedAccountsInfo, err := b.generateDerivedAddresses(generatedAccount, paths)
		if err != nil {
			return errors.Wrap(err, "failed to derive children accounts")
		}

		request.Password = generatedDerivedAccountsInfo[common.PathEIP1581Encryption].PublicKey
		request.KeycardWhisperPrivateKey = generatedDerivedAccountsInfo[common.PathEIP1581Chat].PrivateKey
	}

	acc := multiaccounts.Account{
		KeyUID:        request.KeyUID,
		KDFIterations: request.KdfIterations,
	}

	if acc.KDFIterations == 0 {
		var err error
		acc.KDFIterations, err = b.multiaccountsDB.GetAccountKDFIterationsNumber(acc.KeyUID)
		if err != nil {
			return errors.Wrap(err, "failed to get account kdf iterations number")
		}
	}

	b.UpdateRootDataDir(b.rootDataDir)

	err := b.ensureDBsOpened(acc, request.Password)
	if err != nil {
		return errors.Wrap(asKeystoreResolutionError(err), "failed to open database")
	}

	// Fix any interrupted encryption-scheme migration/rekey before the keystore is used.
	if err := b.repairProfileEncryption(acc.KeyUID, request.Password, acc.KDFIterations); err != nil {
		return errors.Wrap(err, "failed to repair profile encryption")
	}

	defaultCfg := &params.NodeConfig{
		// why we need this? relate PR: https://github.com/status-im/status-go/pull/4014
		KeycardPairingDataFile: filepath.Join(b.rootDataDir, DefaultKeycardPairingDataFileRelativePath),
	}

	defaultCfg.WalletConfig = buildWalletConfig(&request.WalletConfig, &request.WalletSecretsConfig)

	if request.LogFilePath != "" {
		defaultCfg.LogDir = request.LogFilePath
	}

	err = b.UpdateNodeConfigFleet(acc, request.Password, defaultCfg)
	if err != nil {
		return errors.Wrap(err, "failed to update node config fleet")
	}

	err = b.loadNodeConfig(defaultCfg)
	if err != nil {
		return errors.Wrap(err, "failed to load node config")
	}

	if request.RuntimeLogLevel != "" {
		b.config.LogLevel = request.RuntimeLogLevel
	}

	if b.config.WakuV2Config.Enabled && request.WakuV2Nameserver != "" {
		b.config.WakuV2Config.Nameserver = request.WakuV2Nameserver
	}

	b.config.ShhextConfig.BandwidthStatsEnabled = request.BandwidthStatsEnabled

	accountSettings, err := b.GetSettings()
	if err != nil {
		return errors.Wrap(err, "failed to load accountSettings")
	}

	b.overrideNetworks(b.config, &defaultCfg.WalletConfig, accountSettings.ThirdpartyServicesEnabled)

	if request.APIConfig != nil {
		overrideApiConfig(b.config, request.APIConfig)
	}

	b.config.WalletConnectProjectID = request.WalletConnectProjectID

	accountsDB, err := accounts.NewDB(b.appDB)
	if err != nil {
		return errors.Wrap(err, "failed to create accounts db")
	}

	multiAccount, err := b.updateAccountColorHashAndColorID(acc.KeyUID, accountsDB)
	if err != nil {
		return errors.Wrap(err, "failed to update account color hash and color id")
	}
	b.dropUnbackedZeroOnboardedMark(multiAccount)
	b.account = multiAccount

	chatAddr, err := accountsDB.GetChatAddress()
	if err != nil {
		return errors.Wrap(err, "failed to get chat address")
	}

	walletAddr, err := accountsDB.GetWalletAddress()
	if err != nil {
		return errors.Wrap(err, "failed to get wallet address")
	}

	profileKeypair, err := accountsDB.GetProfileKeypair()
	if err != nil {
		return errors.Wrap(err, "failed to get profile keypair")
	}

	err = b.StartNode(b.config)
	if err != nil {
		b.logger.Info("failed to start node")
		return errors.Wrap(err, "failed to start node")
	}

	login := LoginParams{
		Password:       request.Password,
		ChatAddress:    chatAddr,
		MainAccount:    walletAddr,
		ProfileKeypair: profileKeypair,
	}

	err = b.SelectAccount(login, request.ChatPrivateKey())
	if err != nil {
		return errors.Wrap(err, "failed to select account")
	}

	err = b.multiaccountsDB.UpdateAccountTimestamp(acc.KeyUID, time.Now().Unix())
	if err != nil {
		b.logger.Error("failed to update account")
		return errors.Wrap(err, "failed to update account")
	}

	err = b.backfillKeypairsXPubOnLogin(request, accountsDB)
	if err != nil {
		return errors.Wrap(err, "failed to backfill keypairs xpub")
	}

	return nil
}

func (b *StatusBackend) backfillKeypairsXPubOnLogin(request *requests.Login, accountsDB *accounts.Database) error {
	if request.WalletXPub != "" {
		kp, err := accountsDB.GetKeypairByKeyUID(request.KeyUID)
		if err != nil {
			return errors.Wrap(err, "failed to get the profile keypair")
		}
		if kp != nil && kp.XPub == "" {
			extKey, err := extkeys.NewKeyFromString(request.WalletXPub)
			if err != nil {
				return errors.Wrap(err, "invalid wallet xpub provided in the login request")
			}
			if extKey.IsPrivate {
				return errors.New("private extended key provided as the wallet xpub in the login request")
			}
			err = accountsDB.UpdateKeypairXPub(kp.KeyUID, request.WalletXPub, kp.ColdWallet, kp.Clock)
			if err != nil {
				return errors.Wrap(err, "failed to store the profile keypair xpub")
			}
		}
	}

	return b.accountsManager.BackfillKeypairsXPub(request.Password)
}

// UpdateNodeConfigFleet loads the fleet from the settings and updates the node configuration
// If the fleet in settings is empty, or not supported anymore, it will be overridden with the default fleet.
// In that case settings fleet value remain the same, only runtime node configuration is updated.
func (b *StatusBackend) UpdateNodeConfigFleet(acc multiaccounts.Account, password string, config *params.NodeConfig) error {
	if config == nil {
		return nil
	}

	err := b.ensureDBsOpened(acc, password)
	if err != nil {
		return err
	}

	accountSettings, err := b.GetSettings()
	if err != nil {
		return err
	}

	fleet := accountSettings.GetFleet()

	if !params.IsFleetSupported(fleet) {
		effectiveDefault := ResolveDefaultFleet()
		b.logger.Warn("fleet is not supported, overriding with default value",
			zap.String("fleet", fleet),
			zap.String("defaultFleet", effectiveDefault))
		fleet = effectiveDefault
	}

	err = SetFleet(fleet, config)
	if err != nil {
		return err
	}

	return nil
}

// Deprecated: Use loginAccount instead
func (b *StatusBackend) startNodeWithAccount(acc multiaccounts.Account, password string, inputNodeCfg *params.NodeConfig, chatKey *ecdsa.PrivateKey) error {
	b.UpdateRootDataDir(b.rootDataDir)

	err := b.ensureDBsOpened(acc, password)
	if err != nil {
		return err
	}

	// Fix any interrupted encryption-scheme migration/rekey before the keystore is used.
	if err := b.repairProfileEncryption(acc.KeyUID, password, acc.KDFIterations); err != nil {
		return errors.Wrap(err, "failed to repair profile encryption")
	}

	err = b.loadNodeConfig(inputNodeCfg)
	if err != nil {
		return err
	}

	accountsDB, err := accounts.NewDB(b.appDB)
	if err != nil {
		return err
	}

	if acc.ColorHash == nil {
		multiAccount, err := b.updateAccountColorHashAndColorID(acc.KeyUID, accountsDB)
		if err != nil {
			return err
		}
		acc = *multiAccount
	}

	b.dropUnbackedZeroOnboardedMark(&acc)
	b.account = &acc

	err = b.StartNode(b.config)
	if err != nil {
		b.logger.Info("failed to start node", zap.Error(err))
		return err
	}

	chatAddr, err := accountsDB.GetChatAddress()
	if err != nil {
		return err
	}
	walletAddr, err := accountsDB.GetWalletAddress()
	if err != nil {
		return err
	}

	login := LoginParams{
		Password:    password,
		ChatAddress: chatAddr,
		MainAccount: walletAddr,
	}

	err = b.SelectAccount(login, chatKey)
	if err != nil {
		return err
	}

	err = b.multiaccountsDB.UpdateAccountTimestamp(acc.KeyUID, time.Now().Unix())
	if err != nil {
		b.logger.Info("failed to update account")
		return err
	}

	return nil
}

func (b *StatusBackend) accountsDB() (*accounts.Database, error) {
	return accounts.NewDB(b.appDB)
}

func (b *StatusBackend) GetSettings() (*settings.Settings, error) {
	accountsDB, err := b.accountsDB()
	if err != nil {
		return nil, err
	}

	s, err := accountsDB.GetSettings()
	if err != nil {
		return nil, err
	}

	return &s, nil
}

func (b *StatusBackend) GetEnsUsernames() ([]*ens.UsernameDetail, error) {
	db := ens.NewEnsDatabase(b.appDB)
	removed := false
	return db.GetEnsUsernames(&removed)
}

func (b *StatusBackend) Login(keyUID, password string) error {
	err := b.startNodeWithAccount(multiaccounts.Account{KeyUID: keyUID}, password, nil, nil)
	if err == nil {
		b.startTokenManager()
	}
	return err
}

// startTokenManager starts the current node's token manager. It reads the node without
// b.mu, so a logout may have replaced it meanwhile.
func (b *StatusBackend) startTokenManager() {
	if n := b.StatusNode(); n != nil {
		n.StartTokenManager()
	}
}

func (b *StatusBackend) StartNodeWithAccount(acceptedSeq uint64, acc multiaccounts.Account, password string, nodecfg *params.NodeConfig, chatKey *ecdsa.PrivateKey) error {
	return b.startNodeWithAccountLogin(acceptedSeq, acc, password, nodecfg, chatKey, nil)
}

// startNodeWithAccountLogin runs failing, when set, whenever the login won't end logged
// in, before its node.login or the end of its logged out teardown.
func (b *StatusBackend) startNodeWithAccountLogin(acceptedSeq uint64, acc multiaccounts.Account, password string, nodecfg *params.NodeConfig, chatKey *ecdsa.PrivateKey, failing func(error) error) error {
	seq, err := b.loginStarted(acceptedSeq, failing)
	if err != nil {
		return err
	}
	err = b.startNodeWithAccount(acc, password, nodecfg, chatKey)
	if err == nil && nodeLoginFailHook != nil {
		err = nodeLoginFailHook()
	}
	if err != nil {
		b.stopFailedLoginNode(seq)
	}
	// get logged in
	if !b.LocalPairingStateManager.IsPairing() {
		return b.loggedIn(seq, acc.KeyUID, err, failing)
	}
	if err != nil && failing != nil {
		err = failing(err)
		failing = nil
	}
	b.pairingLoginFinished(seq, err, failing)
	return err
}

// nodeLoginFailHook, when set (tests only), runs in startNodeWithAccountLogin once the
// node started. An error fails the login there.
var nodeLoginFailHook func() error

// loggedIn sets the outcome of login seq, then sends its node.login, so a client reading
// the state on node.login sees the outcome. Every failure sends node.login with the
// error. A login logged out while it ran sends nothing and returns ErrLoginCancelled.
// failing is as in startNodeWithAccountLogin.
func (b *StatusBackend) loggedIn(seq uint64, keyUID string, err error, failing func(error) error) error {
	fail := func(err error) error {
		// A login logged out while it ran fails in its teardown, which stops the node
		// before failing runs, so no node.stopped is sent while the gate is up.
		if failing != nil && !b.loginState.orphaned(seq) {
			err = failing(err)
			failing = nil
		}
		return b.loginFailed(seq, err, failing)
	}
	if err != nil {
		return fail(err)
	}
	s, err := b.GetSettings()
	if err != nil {
		return fail(err)
	}

	acc, err := b.getAccountByKeyUID(keyUID)
	if err != nil {
		return fail(err)
	}

	ensUsernames, err := b.GetEnsUsernames()
	if err != nil {
		return fail(err)
	}
	var ensUsernamesJSON json.RawMessage
	if ensUsernames != nil {
		ensUsernamesJSON, err = json.Marshal(ensUsernames)
		if err != nil {
			return fail(err)
		}
	}

	// Armed before the signal: a client may pause synchronously from its LoggedIn handler.
	if platform.IsMobilePlatform() {
		b.memRelease.scheduleAfterLogin(releaseAfterLoginDelay)
		if n := b.StatusNode(); n != nil {
			b.memRelease.watchTokenLists(n.WalletFeed())
		}
	}
	if !b.loginFinished(seq, nil, failing) {
		return ErrLoginCancelled
	}
	signal.SendLoggedIn(seq, acc, s, ensUsernamesJSON, nil)
	b.startTokenManager()
	return nil
}

func (b *StatusBackend) ExportUnencryptedDatabase(acc multiaccounts.Account, password, directory string) error {
	resolved, err := b.resolveProfileSecret(acc.KeyUID, password, acc.KDFIterations)
	if err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.appDB != nil {
		return nil
	}
	if len(b.rootDataDir) == 0 {
		return errors.New("root datadir wasn't provided")
	}

	acc.KDFIterations = resolved.dbKdfIter
	dbPath, err := b.runDBFileMigrations(acc, resolved.secret)
	if err != nil {
		return err
	}

	err = sqlite.DecryptDB(dbPath, directory, resolved.secret, resolved.dbKdfIter)
	if err != nil {
		b.logger.Error("failed to initialize db", zap.Error(err))
		return err
	}
	return nil
}

func (b *StatusBackend) ImportUnencryptedDatabase(acc multiaccounts.Account, password, databasePath string) error {
	resolved, err := b.resolveProfileSecret(acc.KeyUID, password, acc.KDFIterations)
	if err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.appDB != nil {
		return nil
	}

	path, err := b.getAppDBPath(acc.KeyUID)
	if err != nil {
		return err
	}

	err = sqlite.EncryptDB(databasePath, path, resolved.secret, resolved.dbKdfIter, signal.SendReEncryptionStarted, signal.SendReEncryptionFinished)
	if err != nil {
		b.logger.Error("failed to initialize db", zap.Error(err))
		return err
	}
	return nil
}

func (b *StatusBackend) reEncryptKeyStoreDir(currentPassword string, newPassword string) error {
	err := b.accountsManager.ReEncryptKeyStoreDir(currentPassword, newPassword)
	if err != nil {
		return fmt.Errorf("ReEncryptKeyStoreDir error: %v", err)
	}
	return nil
}

// ChangeDatabasePassword re-encrypts the profile's secrets from password to newPassword.
//   - profile on the DEK scheme, rekey=false → fast path: only the wrapped-DEK file is re-wrapped (no new DEK is generated)
//   - profile on the DEK scheme, rekey=true → deep rekey: fresh DEK, databases and keystore re-encrypted (new DEK is generated)
//   - legacy profile → one-time migration to the DEK scheme (full re-encryption, new DEK is generated)
func (b *StatusBackend) ChangeDatabasePassword(keyUID string, password string, newPassword string, rekey bool) error {
	restart, err := b.changeDatabasePasswordSerialized(keyUID, password, newPassword, rekey)
	if restart != nil {
		restart()
	}
	return err
}

// changeDatabasePasswordSerialized holds the re-encryption lock for the whole mutation, returns the node-restart step
// (when one is needed) to run after unlocking the lock.
func (b *StatusBackend) changeDatabasePasswordSerialized(keyUID, password, newPassword string, rekey bool) (restart func(), err error) {
	b.reEncryptionMu.Lock()
	defer b.reEncryptionMu.Unlock()

	marked, err := b.isZeroOnboarded(keyUID)
	if err != nil {
		return nil, err
	}
	// A new DEK would lock out the client's stored one if clearing the mark then failed.
	if marked && (rekey || !envelope.Exists(b.rootDataDir, keyUID)) {
		return nil, ErrZeroOnboardedRekeyNotAllowed
	}
	restart, err = b.changeDatabasePasswordLocked(keyUID, password, newPassword, rekey)
	if err != nil || !marked {
		return restart, err
	}
	if err := reEncryptionCrash("change-password:before-mark-clear"); err != nil {
		return restart, err
	}
	return restart, b.clearZeroOnboarded(keyUID)
}

func (b *StatusBackend) changeDatabasePasswordLocked(keyUID, password, newPassword string, rekey bool) (restart func(), err error) {
	if envelope.Exists(b.rootDataDir, keyUID) {
		if !rekey {
			// Fast path: nothing that is open (databases, keystore, node) changes.
			if err := envelope.Rewrap(b.rootDataDir, keyUID, password, newPassword); err != nil {
				if !errors.Is(err, envelope.ErrInvalidKEK) {
					return nil, err
				}
				resolved, rerr := b.resolveProfileSecret(keyUID, password, 0)
				if rerr != nil || !resolved.migrated {
					return nil, err
				}
				if werr := envelope.Write(b.rootDataDir, keyUID, resolved.secret, newPassword, resolved.dbKdfIter); werr != nil {
					return nil, werr
				}
			}
			b.refreshSecretCacheKEK(keyUID, newPassword)
			return nil, nil
		}
		return b.rekeyProfile(keyUID, password, newPassword)
	}
	return b.migrateProfileToDEK(keyUID, password, newPassword)
}

// isCurrentAccountOpen reports whether the currently opened app DB belongs to the given profile.
func (b *StatusBackend) isCurrentAccountOpen(keyUID string) (bool, error) {
	internalDbPath, err := dbsetup.GetDBFilename(b.appDB)
	if err != nil {
		return false, fmt.Errorf("failed to get database file name, %w", err)
	}

	appDBPath, err := b.getAppDBPath(keyUID)
	if err != nil {
		return false, err
	}

	// In order to overcome Mac OS symlink issue, we check if the internalDbPath contains the appDBPath.
	// Cause on macOS, `/var` is actually a symlink to `/private/var`.
	return internalDbPath != "" && strings.Contains(internalDbPath, appDBPath), nil
}

// restartNodeAfterReEncryption preserves the historical restart-after-password-change behavior.
// The session continues across it: same state and seq, no node.login. A logout or a
// failed restart ends the session and tears down what the restart opened, and no login
// begins until then. A session logged out before the restart is not restarted.
func (b *StatusBackend) restartNodeAfterReEncryption(acc *multiaccounts.Account, password string, state LoginStateKind, seq uint64) {
	tornDownNodeRan := false
	defer func() {
		b.loginState.restartEnded(seq)
		b.sendTeardownNodeStopped(tornDownNodeRan)
	}()
	if !b.loginState.restartStarted(state, seq) {
		b.logger.Info("session logged out during re-encryption, not restarting the node")
		return
	}

	err := b.StopNode()
	if err != nil {
		b.logger.Error("failed to stop node", zap.Error(err))
		tornDownNodeRan = b.endRestartedSession(seq)
		return
	}

	err = b.startNodeWithAccount(*acc, password, b.config, nil)
	if err != nil {
		b.logger.Error("failed to start node", zap.Error(err))
		tornDownNodeRan = b.endRestartedSession(seq)
		return
	}
	if b.loginState.orphaned(seq) {
		b.logger.Info("session logged out during the node restart, tearing it down")
		tornDownNodeRan = b.tearDownLoggedOutSession()
		return
	}
	b.startTokenManager()
}

// reEncryptionRestart opens the node restart window of the open profile's session before
// the re-encryption exports its databases, so a logout meanwhile orphans the session and
// no login opens the databases until the window ends. It returns the restart step to run
// after the re-encryption, nil for a profile that isn't open, and the window's end when
// no restart runs.
func (b *StatusBackend) reEncryptionRestart(acc *multiaccounts.Account, isCurrentAccount bool) (restartWith func(password string) func(), endWithoutRestart func()) {
	if !isCurrentAccount {
		return func(string) func() { return nil }, func() {}
	}
	state, seq := b.loginState.restartWindowStarted()
	restartWith = func(password string) func() {
		return func() { b.restartNodeAfterReEncryption(acc, password, state, seq) }
	}
	return restartWith, func() { b.loginState.restartEnded(seq) }
}

// endRestartedSession ends session seq after its node failed to restart, and tears down
// what the restart opened. It reports whether a node ran.
func (b *StatusBackend) endRestartedSession(seq uint64) bool {
	b.loginState.endSession(seq)
	return b.tearDownLoggedOutSession()
}

// reEncryptionCrashHook, when set (tests only), simulates a process crash at named boundaries of the migration/rekey flows.
// A returned error aborts the flow at that exact point with no further cleanup, leaving the on-disk state for login-time repair.
var reEncryptionCrashHook func(stage string) error

func reEncryptionCrash(stage string) error {
	if reEncryptionCrashHook == nil {
		return nil
	}
	return reEncryptionCrashHook(stage)
}

func verifyDBKey(path, key string, kdfIter int) error {
	db, err := sqlite.OpenDB(path, key, kdfIter)
	if err != nil {
		return err
	}
	return db.Close()
}

// migrateProfileToDEK performs the one-time migration of a legacy profile to the DEK scheme, both databases and
// the keystore are re-encrypted with a fresh random DEK, wrapped with newKEK.
func (b *StatusBackend) migrateProfileToDEK(keyUID, oldKEK, newKEK string) (restart func(), err error) {
	acc, err := b.multiaccountsDB.GetAccount(keyUID)
	if err != nil {
		return nil, err
	}

	isCurrentAccount, err := b.isCurrentAccountOpen(keyUID)
	if err != nil {
		return nil, err
	}
	restartWith, endWithoutRestart := b.reEncryptionRestart(acc, isCurrentAccount)
	defer func() {
		if restart == nil {
			endWithoutRestart()
		}
	}()

	appDBPath, err := b.getAppDBPath(keyUID)
	if err != nil {
		return nil, err
	}
	walletDBPath, err := b.getWalletDBPath(keyUID)
	if err != nil {
		return nil, err
	}

	// Verify oldKEK before starting the migration
	if err := verifyDBKey(appDBPath, oldKEK, acc.KDFIterations); err != nil {
		return nil, fmt.Errorf("old password verification failed: %w", err)
	}

	dek, err := envelope.Generate()
	if err != nil {
		return nil, err
	}

	signal.SendReEncryptionStarted()
	defer signal.SendReEncryptionFinished()

	// Envelope first, wrapped with the OLD KEK: if crash happens login keeps working via the raw-password fallbacks and repair
	if err := envelope.Write(b.rootDataDir, keyUID, dek, oldKEK, sqlite.ReducedKDFIterationsNumber); err != nil {
		return nil, err
	}
	if err := reEncryptionCrash("migrate:envelope-written"); err != nil {
		return nil, err
	}

	// Keystore to the DEK. On error don't remove the envelope, so next login-time repair can determine the actual state
	if err := b.reEncryptKeyStoreDir(oldKEK, dek); err != nil {
		return nil, fmt.Errorf("failed to re-encrypt keystore: %w", err)
	}
	if err := reEncryptionCrash("migrate:keystore-reencrypted"); err != nil {
		return nil, err
	}

	revertKeystoreAndEnvelope := func() {
		if err := b.reEncryptKeyStoreDir(dek, oldKEK); err != nil {
			b.logger.Error("failed to revert keystore re-encryption; repair will run at next login", zap.Error(err))
			return // keep the envelope: the keystore may be on the DEK and need it
		}
		_ = envelope.Remove(b.rootDataDir, keyUID)
	}

	// Export both databases before swapping either, so no revert-re-encryption is needed
	appTmpPath, appCleanup, err := b.createTempDBFile("v4.db")
	if err != nil {
		revertKeystoreAndEnvelope()
		return nil, err
	}
	defer appCleanup()
	err = sqlite.ExportDBWithKDFChange(appDBPath, oldKEK, acc.KDFIterations, appTmpPath, dek, sqlite.ReducedKDFIterationsNumber, nil, nil)
	if err != nil {
		revertKeystoreAndEnvelope()
		return nil, fmt.Errorf("failed to export app database: %w", err)
	}

	walletTmpPath, walletCleanup, err := b.createTempDBFile("wallet.db")
	if err != nil {
		revertKeystoreAndEnvelope()
		return nil, err
	}
	defer walletCleanup()
	err = sqlite.ExportDBWithKDFChange(walletDBPath, oldKEK, acc.KDFIterations, walletTmpPath, dek, sqlite.ReducedKDFIterationsNumber, nil, nil)
	if err != nil {
		revertKeystoreAndEnvelope()
		return nil, fmt.Errorf("failed to export wallet database: %w", err)
	}
	if err := reEncryptionCrash("migrate:dbs-exported"); err != nil {
		return nil, err
	}

	// Replacing the database files requires closing all connections to them first
	if isCurrentAccount {
		_ = b.logoutKeepingLoginState()
	}

	// Swap both databases
	replaceCleanup, err := replaceDBFile(appDBPath, appTmpPath)
	if replaceCleanup != nil {
		replaceCleanup()
	}
	if err != nil {
		revertKeystoreAndEnvelope()
		return restartWith(oldKEK), err
	}
	if err := reEncryptionCrash("migrate:app-swapped"); err != nil {
		return nil, err
	}

	replaceCleanup, err = replaceDBFile(walletDBPath, walletTmpPath)
	if replaceCleanup != nil {
		replaceCleanup()
	}
	if err != nil {
		// The app DB is already on the DEK, no rollback from here, the wallet DB stays on the old password, the next login will repair it
		b.logger.Error("wallet database swap failed mid-migration; will be repaired at login", zap.Error(err))
		return restartWith(oldKEK), err
	}
	if err := reEncryptionCrash("migrate:dbs-swapped"); err != nil {
		return nil, err
	}

	// The kdf value lives inside the envelope, keep the column in sync for observability
	if err := b.multiaccountsDB.UpdateAccountKDFIterations(keyUID, sqlite.ReducedKDFIterationsNumber); err != nil {
		b.logger.Error("failed to update kdfIterations after migration", zap.Error(err))
	}

	// Commit the new KEK
	if err := envelope.Rewrap(b.rootDataDir, keyUID, oldKEK, newKEK); err != nil {
		// Fully migrated but still wrapped with the old password, report failure so the client keeps using the old password
		return restartWith(oldKEK), err
	}

	b.clearProfileSecretCache()

	return restartWith(newKEK), nil
}

// rekeyProfile performs a deep rekey of a profile already on the DEK scheme - a new DEK is generated and the databases
// and keystore are re-encrypted with it.
func (b *StatusBackend) rekeyProfile(keyUID, oldKEK, newKEK string) (restart func(), err error) {
	// Verify oldKEK before anything is touched
	oldDEK, dbKdfIter, err := envelope.Unwrap(b.rootDataDir, keyUID, oldKEK)
	if err != nil {
		return nil, err
	}

	acc, err := b.multiaccountsDB.GetAccount(keyUID)
	if err != nil {
		return nil, err
	}

	isCurrentAccount, err := b.isCurrentAccountOpen(keyUID)
	if err != nil {
		return nil, err
	}
	restartWith, endWithoutRestart := b.reEncryptionRestart(acc, isCurrentAccount)
	defer func() {
		if restart == nil {
			endWithoutRestart()
		}
	}()

	newDEK, err := envelope.Generate()
	if err != nil {
		return nil, err
	}

	signal.SendReEncryptionStarted()
	defer signal.SendReEncryptionFinished()

	// Pending envelope first (new DEK wrapped with the OLD KEK): every crash state below stays openable with the old password
	if err := envelope.WritePending(b.rootDataDir, keyUID, newDEK, oldKEK, sqlite.ReducedKDFIterationsNumber); err != nil {
		return nil, err
	}
	if err := reEncryptionCrash("rekey:pending-written"); err != nil {
		return nil, err
	}

	abort := func() {
		_ = envelope.RemovePending(b.rootDataDir, keyUID)
	}

	// Export both databases from old DEK to new DEK
	appDBPath, err := b.getAppDBPath(keyUID)
	if err != nil {
		abort()
		return nil, err
	}
	walletDBPath, err := b.getWalletDBPath(keyUID)
	if err != nil {
		abort()
		return nil, err
	}

	appTmpPath, appCleanup, err := b.createTempDBFile("v4.db")
	if err != nil {
		abort()
		return nil, err
	}
	defer appCleanup()
	err = sqlite.ExportDBWithKDFChange(appDBPath, oldDEK, dbKdfIter, appTmpPath, newDEK, sqlite.ReducedKDFIterationsNumber, nil, nil)
	if err != nil {
		abort()
		return nil, fmt.Errorf("failed to export app database: %w", err)
	}

	walletTmpPath, walletCleanup, err := b.createTempDBFile("wallet.db")
	if err != nil {
		abort()
		return nil, err
	}
	defer walletCleanup()
	err = sqlite.ExportDBWithKDFChange(walletDBPath, oldDEK, dbKdfIter, walletTmpPath, newDEK, sqlite.ReducedKDFIterationsNumber, nil, nil)
	if err != nil {
		abort()
		return nil, fmt.Errorf("failed to export wallet database: %w", err)
	}
	if err := reEncryptionCrash("rekey:dbs-exported"); err != nil {
		return nil, err
	}

	// Keystore from old DEK to new DEK. On error don't remove the pending envelope, so next login-time repair can determine the actual state
	if err := b.reEncryptKeyStoreDir(oldDEK, newDEK); err != nil {
		return nil, fmt.Errorf("failed to re-encrypt keystore: %w", err)
	}
	if err := reEncryptionCrash("rekey:keystore-reencrypted"); err != nil {
		return nil, err
	}

	// Replacing the database files requires closing all connections to them first
	if isCurrentAccount {
		_ = b.logoutKeepingLoginState()
	}

	// Swap both databases
	replaceCleanup, err := replaceDBFile(appDBPath, appTmpPath)
	if replaceCleanup != nil {
		replaceCleanup()
	}
	if err != nil {
		// Nothing swapped yet, roll the keystore back and abort cleanly
		if revertErr := b.reEncryptKeyStoreDir(newDEK, oldDEK); revertErr != nil {
			b.logger.Error("failed to revert keystore re-encryption; repair will run at login", zap.Error(revertErr))
			return restartWith(oldKEK), err
		}
		abort()
		return restartWith(oldKEK), err
	}
	if err := reEncryptionCrash("rekey:app-swapped"); err != nil {
		return nil, err
	}

	replaceCleanup, err = replaceDBFile(walletDBPath, walletTmpPath)
	if replaceCleanup != nil {
		replaceCleanup()
	}
	if err != nil {
		// The app DB is already on the new DEK, no rollback from here, the pending envelope keeps the profile openable, the next login will repair it
		b.logger.Error("wallet database swap failed mid-rekey; will be repaired at login", zap.Error(err))
		return restartWith(oldKEK), err
	}
	if err := reEncryptionCrash("rekey:dbs-swapped"); err != nil {
		return nil, err
	}

	// Commit the new DEK wrapped with the new KEK
	if err := envelope.Write(b.rootDataDir, keyUID, newDEK, newKEK, sqlite.ReducedKDFIterationsNumber); err != nil {
		// Databases and keystore are on the new DEK, the pending envelope (old password) still opens them, the next login will repair it
		return restartWith(oldKEK), err
	}
	if err := reEncryptionCrash("rekey:committed"); err != nil {
		return nil, err
	}

	_ = envelope.RemovePending(b.rootDataDir, keyUID)

	b.clearProfileSecretCache()

	return restartWith(newKEK), nil
}

func (b *StatusBackend) createTempDBFile(pattern string) (tmpDbPath string, cleanup func(), err error) {
	if len(b.rootDataDir) == 0 {
		err = errors.New("root datadir wasn't provided")
		return
	}
	rootDataDir := b.rootDataDir
	//On iOS, the rootDataDir value does not contain a trailing slash.
	//This is causing an incorrectly formatted temporary file path to be generated, leading to an "operation not permitted" error.
	//e.g. value of rootDataDir is `/var/mobile/.../12906D5A-E831-49E9-BBE7-5FFE8E805D8A/Library`,
	//the file path generated is something like `/var/mobile/.../12906D5A-E831-49E9-BBE7-5FFE8E805D8A/123-v4.db`
	//which removed `Library` from the path.
	if !strings.HasSuffix(rootDataDir, "/") {
		rootDataDir += "/"
	}
	file, err := os.CreateTemp(filepath.Dir(rootDataDir), "*-"+pattern)
	if err != nil {
		return
	}
	err = file.Close()
	if err != nil {
		return
	}

	tmpDbPath = file.Name()
	cleanup = func() {
		filePath := file.Name()
		_ = os.Remove(filePath)
		_ = os.Remove(filePath + "-wal")
		_ = os.Remove(filePath + "-shm")
		_ = os.Remove(filePath + "-journal")
	}
	return
}

func replaceDBFile(dbPath string, newDBPath string) (cleanup func(), err error) {
	err = os.Rename(newDBPath, dbPath)
	if err != nil {
		return
	}

	cleanup = func() {
		_ = os.Remove(dbPath + "-wal")
		_ = os.Remove(dbPath + "-shm")
		_ = os.Rename(newDBPath+"-wal", dbPath+"-wal")
		_ = os.Rename(newDBPath+"-shm", dbPath+"-shm")
	}

	return
}

// ConvertToKeycardAccount converts the profile to a keycard profile as described by the request.
func (b *StatusBackend) ConvertToKeycardAccount(request *requests.ConvertToKeycardAccount) error {
	account := request.Account
	oldPassword := request.OldPassword
	newPassword := request.NewPassword
	if request.KeycardSecureChannelV2 {
		account.KeycardPairing = multiaccounts.KeycardPairingSecureChannelV2
	}
	// An empty KeycardPairing would leave the converted account looking like a regular one
	if account.KeycardPairing == "" {
		return errors.New("keycard pairing missing: set the account's keycard pairing, or KeycardSecureChannelV2 for keycards without pairing")
	}

	messenger := b.Messenger()
	if messenger == nil {
		return errors.New("cannot resolve messenger instance")
	}

	err := b.multiaccountsDB.UpdateAccountKeycardPairing(account.KeyUID, account.KeycardPairing)
	if err != nil {
		return err
	}

	err = b.ensureDBsOpened(account, oldPassword)
	if err != nil {
		return err
	}

	accountDB, err := accounts.NewDB(b.appDB)
	if err != nil {
		return err
	}

	err = accountDB.SaveSettingField(settings.Mnemonic, nil)
	if err != nil {
		return err
	}

	err = accountDB.SaveSettingField(settings.ProfileMigrationNeeded, false)
	if err != nil {
		return err
	}

	err = messenger.MigrateKeypairToColdWallet(context.Background(), account.KeyUID, oldPassword, accsmanagementtypes.ColdWalletTypeStatusKeycard)
	if err != nil {
		return err
	}

	if envelope.Exists(b.rootDataDir, account.KeyUID) {
		if err := b.ChangeDatabasePassword(account.KeyUID, oldPassword, newPassword, false); err != nil {
			return err
		}
		b.updateSessionAccountKeycardPairing(account.KeyUID, account.KeycardPairing)
		return nil
	}

	err = b.closeDBs()
	if err != nil {
		return err
	}

	return b.ChangeDatabasePassword(account.KeyUID, oldPassword, newPassword, false)
}

func (b *StatusBackend) updateSessionAccountKeycardPairing(keyUID, keycardPairing string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.account != nil && b.account.KeyUID == keyUID {
		b.account.KeycardPairing = keycardPairing
		b.loginState.refreshAccount(b.account)
	}
}

// CreateAccountAndLogin creates a new account and logs in with it.
func (b *StatusBackend) CreateAccountAndLogin(acceptedSeq uint64, request *requests.CreateAccount) (*multiaccounts.Account, error) {
	validation := &requests.CreateAccountValidation{
		AllowEmptyDisplayName: true,
	}
	if err := request.Validate(validation); err != nil {
		return nil, err
	}

	mnemonic, err := common.CreateRandomMnemonicWithDefaultLength()
	if err != nil {
		return nil, err
	}

	return b.startNodeWithChatKeyOrMnemonic(
		acceptedSeq,
		request,
		mnemonic,
		nil,
		false,
	)
}

// RestoreAccountAndLogin restores an account and logs in with it.
func (b *StatusBackend) RestoreAccountAndLogin(acceptedSeq uint64, request *requests.RestoreAccount) (*multiaccounts.Account, error) {
	if err := request.Validate(false); err != nil {
		return nil, err
	}

	return b.startNodeWithChatKeyOrMnemonic(
		acceptedSeq,
		&request.CreateAccount,
		request.Mnemonic,
		nil,
		true,
	)
}

func (b *StatusBackend) RestoreKeycardAccountAndLogin(acceptedSeq uint64, request *requests.RestoreAccount) (*multiaccounts.Account, error) {
	if err := request.Validate(true); err != nil {
		return nil, err
	}

	return b.startNodeWithChatKeyOrMnemonic(
		acceptedSeq,
		&request.CreateAccount,
		request.Mnemonic,
		request.Keycard,
		true,
	)
}

func (b *StatusBackend) GetKeyUIDByMnemonic(mnemonic string) (string, error) {
	genAccount, err := generator.CreateAccountFromMnemonic(mnemonic, "")
	if err != nil {
		return "", err
	}

	accInfo := genAccount.ToIdentifiedAccountInfo()

	return accInfo.KeyUID, nil
}

func (b *StatusBackend) generateAccount(mnemonic string) (genAcc *generator.Account, accInfo generator.GeneratedAccountInfo, err error) {
	finalMnemonic := mnemonic
	if mnemonic == "" {
		finalMnemonic, err = common.CreateRandomMnemonicWithDefaultLength()
		if err != nil {
			return
		}
	}

	genAcc, err = generator.CreateAccountFromMnemonic(finalMnemonic, "")
	if err != nil {
		return
	}

	accInfo = genAcc.ToGeneratedAccountInfo(finalMnemonic)
	return
}

func (b *StatusBackend) generateDerivedAddresses(genAcc *generator.Account, paths []string) (genDerivedAccounts map[string]*generator.Account, genDerivedAccountsInfo map[string]generator.AccountInfo, err error) {
	genDerivedAccounts, err = generator.DeriveChildrenFromAccount(genAcc, paths)
	if err != nil {
		return
	}

	genDerivedAccountsInfo = make(map[string]generator.AccountInfo, 0)
	for path, acc := range genDerivedAccounts {
		genDerivedAccountsInfo[path] = acc.ToAccountInfo()
	}

	return
}

func (b *StatusBackend) buildAccount(request *requests.CreateAccount, keyUID string, customizationColorClock uint64) (*multiaccounts.Account, error) {
	err := b.OpenAccounts()
	if err != nil {
		return nil, err
	}

	acc := &multiaccounts.Account{
		KeyUID:                  keyUID,
		Name:                    request.DisplayName,
		CustomizationColor:      multiacccommon.CustomizationColor(request.CustomizationColor),
		CustomizationColorClock: customizationColorClock,
		KDFIterations:           request.KdfIterations,
		Timestamp:               time.Now().Unix(),
	}

	if acc.KDFIterations == 0 {
		acc.KDFIterations = dbsetup.ReducedKDFIterationsNumber
	}

	count, err := b.multiaccountsDB.GetAccountsCount()
	if err != nil {
		return nil, err
	}
	if count == 0 {
		acc.HasAcceptedTerms = true
	}

	if request.ImagePath != "" {
		imageCropRectangle := request.ImageCropRectangle
		if imageCropRectangle == nil {
			// Default crop rectangle used by mobile
			imageCropRectangle = &requests.ImageCropRectangle{
				Ax: 0,
				Ay: 0,
				Bx: 1000,
				By: 1000,
			}
		}

		iis, err := images.GenerateIdentityImages(request.ImagePath,
			imageCropRectangle.Ax, imageCropRectangle.Ay, imageCropRectangle.Bx, imageCropRectangle.By)

		if err != nil {
			return nil, err
		}
		acc.Images = iis
	}

	return acc, nil
}

func (b *StatusBackend) prepareSettings(request *requests.CreateAccount, mnemonic string, keyUID string, masterAddress string,
	derivedAddresses map[string]generator.AccountInfo, restoreAccount bool) (*settings.Settings, error) {
	s, err := defaultSettings(keyUID, masterAddress, derivedAddresses)
	if err != nil {
		return nil, err
	}

	s.DeviceName = request.DeviceName
	s.DisplayName = request.DisplayName
	s.PreviewPrivacy = request.PreviewPrivacy
	s.CurrentNetwork = request.CurrentNetwork
	s.TestNetworksEnabled = request.TestNetworksEnabled
	s.AutoRefreshTokensEnabled = request.AutoRefreshTokensEnabled
	if !restoreAccount {
		s.Mnemonic = &mnemonic
		s.MnemonicWasNotShown = true
	}

	if request.WakuV2Fleet != "" {
		s.Fleet = &request.WakuV2Fleet
	}

	s.ThirdpartyServicesEnabled = request.ThirdpartyServicesEnabled

	return s, nil
}

func (b *StatusBackend) prepareConfig(request *requests.CreateAccount, keyUID string, installationID string) (*params.NodeConfig, error) {
	nodeConfig, err := DefaultNodeConfig(installationID, keyUID, request)
	if err != nil {
		return nil, err
	}

	return nodeConfig, nil
}

func (b *StatusBackend) prepareWalletAccount(request *requests.CreateAccount) *accsmanagementtypes.AccountCreationDetails {
	return &accsmanagementtypes.AccountCreationDetails{
		Path:    common.PathDefaultWalletAccount,
		Name:    walletAccountDefaultName,
		Emoji:   walletAccountDefaultEmoji,
		ColorID: request.CustomizationColor,
	}
}

func (b *StatusBackend) prepareKeypair(request *requests.CreateAccount, keyUID string, masterAddress string,
	derivedAddresses map[string]generator.AccountInfo, restoreAccount bool, walletXPub string,
	coldWallet accsmanagementtypes.ColdWalletType) (keypair *accsmanagementtypes.Keypair, err error) {
	// set up keypair
	keypair = &accsmanagementtypes.Keypair{
		Name:                    request.DisplayName,
		KeyUID:                  keyUID,
		Type:                    accsmanagementtypes.KeypairTypeProfile,
		DerivedFrom:             masterAddress,
		LastUsedDerivationIndex: 0,
		XPub:                    walletXPub,
		ColdWallet:              coldWallet,
	}

	// add chat account
	chatDerivedAccount := derivedAddresses[common.PathEIP1581Chat]
	keypair.Accounts = append(keypair.Accounts, &accsmanagementtypes.Account{
		PublicKey: types.Hex2Bytes(chatDerivedAccount.PublicKey),
		KeyUID:    keypair.KeyUID,
		Address:   types.HexToAddress(chatDerivedAccount.Address),
		Chat:      true,
		Path:      common.PathEIP1581Chat,
		Position:  -1, // When creating a new account, the chat account should have position -1, cause it doesn't participate
		Operable:  accsmanagementtypes.AccountFullyOperable,
	})

	// add wallet account
	walletDerivedAccount := derivedAddresses[common.PathDefaultWalletAccount]
	keypair.Accounts = append(keypair.Accounts, &accsmanagementtypes.Account{
		PublicKey:          types.Hex2Bytes(walletDerivedAccount.PublicKey),
		KeyUID:             keypair.KeyUID,
		Address:            types.HexToAddress(walletDerivedAccount.Address),
		ColorID:            multiacccommon.CustomizationColor(request.CustomizationColor),
		Emoji:              walletAccountDefaultEmoji,
		Wallet:             true,
		Path:               common.PathDefaultWalletAccount,
		Name:               walletAccountDefaultName,
		AddressWasNotShown: !restoreAccount,
		Position:           0, // When creating a new account, the wallet account should have position 0, cause it's the default wallet account
		Operable:           accsmanagementtypes.AccountFullyOperable,
	})

	return
}

func (b *StatusBackend) prepareForKeycard(request *requests.CreateAccount, multiAccount *multiaccounts.Account,
	nodeConfig *params.NodeConfig) error {
	if request.KeycardInstanceUID == "" {
		return nil
	}

	if request.KeycardSecureChannelV2 {
		multiAccount.KeycardPairing = multiaccounts.KeycardPairingSecureChannelV2
		return nil
	}

	if request.KeycardPairingKey != "" {
		// KeycardPairingKey is used only on mobile
		multiAccount.KeycardPairing = request.KeycardPairingKey
	} else {
		// KeycardPairingDataFile is used only on desktop
		kp := wallet.NewKeycardPairings()
		kp.SetKeycardPairingsFile(nodeConfig.KeycardPairingDataFile)
		pairings, err := kp.GetPairings()
		if err != nil {
			return errors.Wrap(err, "failed to get keycard pairings")
		}

		keycard, ok := pairings[request.KeycardInstanceUID]
		if !ok {
			return errors.New("keycard not found in pairings file")
		}

		multiAccount.KeycardPairing = keycard.Key
	}

	return nil
}

func (b *StatusBackend) ConvertToRegularAccount(mnemonic string, currPassword string, newPassword string) error {
	messenger := b.Messenger()
	if messenger == nil {
		return errors.New("cannot resolve messenger instance")
	}

	mnemonicNoExtraSpaces := strings.Join(strings.Fields(mnemonic), " ")
	_, generatedAccountInfo, err := b.generateAccount(mnemonicNoExtraSpaces)
	if err != nil {
		return err
	}

	kdfIterations, err := b.multiaccountsDB.GetAccountKDFIterationsNumber(generatedAccountInfo.KeyUID)
	if err != nil {
		return err
	}

	err = b.ensureDBsOpened(multiaccounts.Account{KeyUID: generatedAccountInfo.KeyUID, KDFIterations: kdfIterations}, currPassword)
	if err != nil {
		return err
	}

	db, err := accounts.NewDB(b.appDB)
	if err != nil {
		return err
	}

	err = b.multiaccountsDB.UpdateAccountKeycardPairing(generatedAccountInfo.KeyUID, "")
	if err != nil {
		return err
	}

	err = messenger.MigrateColdWalletKeypairToApp(context.Background(), mnemonicNoExtraSpaces, currPassword)
	if err != nil {
		return err
	}

	err = db.SaveSettingField(settings.ProfileMigrationNeeded, false)
	if err != nil {
		return err
	}

	if envelope.Exists(b.rootDataDir, generatedAccountInfo.KeyUID) {
		if err := b.ChangeDatabasePassword(generatedAccountInfo.KeyUID, currPassword, newPassword, false); err != nil {
			return err
		}
		b.updateSessionAccountKeycardPairing(generatedAccountInfo.KeyUID, "")
		return nil
	}

	err = b.closeDBs()
	if err != nil {
		return err
	}

	return b.ChangeDatabasePassword(generatedAccountInfo.KeyUID, currPassword, newPassword, false)
}

func (b *StatusBackend) VerifyProfilePassword(password string) (bool, error) {
	return b.statusNode.AccountService().VerifyPassword(password)
}

// ProfileEncryptionInfo reports whether the profile uses the DEK encryption scheme
func (b *StatusBackend) ProfileEncryptionInfo(keyUID string) (migrated bool) {
	return envelope.Exists(b.rootDataDir, keyUID)
}

func (b *StatusBackend) VerifyDatabasePassword(keyUID string, password string) error {
	kdfIterations, err := b.multiaccountsDB.GetAccountKDFIterationsNumber(keyUID)
	if err != nil {
		return err
	}

	if !b.appDBExists(keyUID) || !b.walletDBExists(keyUID) {
		return errors.New("one or more databases not created")
	}

	err = b.ensureDBsOpened(multiaccounts.Account{KeyUID: keyUID, KDFIterations: kdfIterations}, password)
	if err != nil {
		return err
	}

	err = b.closeDBs()
	if err != nil {
		return err
	}

	return nil
}

func EnrichMultiAccountByPublicKey(account *multiaccounts.Account, chatPublicKey types.HexBytes) error {
	pk := string(chatPublicKey.Bytes())
	colorHash, err := colorhash.GenerateFor(pk)
	if err != nil {
		return err
	}
	account.ColorHash = colorHash

	colorID, err := identityutils.ToColorID(pk)
	if err != nil {
		return err
	}
	account.ColorID = colorID

	return nil
}

func (b *StatusBackend) StartNodeWithChatKeyOrMnemonic(
	request *requests.CreateAccount,
	mnemonic string, // empty mnemonic is used for keycard account, not empty for regular account
	keycardData *requests.KeycardData, // nil for regular account, not nil for account with already set keycard
	restoreAccount bool,
) (*multiaccounts.Account, error) {
	return b.startNodeWithChatKeyOrMnemonic(0, request, mnemonic, keycardData, restoreAccount)
}

func (b *StatusBackend) startNodeWithChatKeyOrMnemonic(
	acceptedSeq uint64,
	request *requests.CreateAccount,
	mnemonic string,
	keycardData *requests.KeycardData,
	restoreAccount bool,
) (_ *multiaccounts.Account, err error) {
	seq, err := b.loginStarted(acceptedSeq, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err == nil {
			return
		}
		if b.LocalPairingStateManager.IsPairing() {
			b.loginFinished(seq, err, nil)
			return
		}
		_ = b.LoginFailed(seq, err)
	}()
	b.creationMu.Lock()
	defer b.creationMu.Unlock()

	// very important to update root data dir here
	b.UpdateRootDataDir(request.RootDataDir)

	if err := b.validateZeroOnboardedCreation(request, keycardData, restoreAccount); err != nil {
		return nil, err
	}

	var (
		isKeycard               = request.KeycardInstanceUID != ""
		keyUID                  string
		masterAddress           string
		chatPrivateKey          *ecdsa.PrivateKey // set only for keycard account
		chatPublicKey           types.HexBytes
		customizationColorClock uint64 // not sure if we need this customizationColorClock at all since the desktop app doesn't use it
		derivedAddresses        = map[string]generator.AccountInfo{
			common.PathWalletRoot:           {},
			common.PathEIP1581Root:          {},
			common.PathEIP1581Chat:          {},
			common.PathDefaultWalletAccount: {},
		}
		keypairToStoreDirectly *accsmanagementtypes.Keypair
		walletXPub             string
		coldWallet             accsmanagementtypes.ColdWalletType
	)

	if keycardData != nil { // means that the keycard is already set, details already on it
		keyUID = keycardData.KeyUID
		masterAddress = keycardData.Address
		walletXPub = keycardData.WalletXPub
		coldWallet = keycardData.ColdWallet

		derivedAddresses[common.PathWalletRoot] = generator.AccountInfo{
			AccountPublicInfo: generator.AccountPublicInfo{
				Address: keycardData.WalletRootAddress,
			},
		}
		derivedAddresses[common.PathEIP1581Root] = generator.AccountInfo{
			AccountPublicInfo: generator.AccountPublicInfo{
				Address: keycardData.Eip1581Address,
			},
		}
		derivedAddresses[common.PathEIP1581Chat] = generator.AccountInfo{
			AccountPublicInfo: generator.AccountPublicInfo{
				Address:   keycardData.WhisperAddress,
				PublicKey: keycardData.WhisperPublicKey,
			},
			PrivateKey: keycardData.WhisperPrivateKey,
		}
		derivedAddresses[common.PathDefaultWalletAccount] = generator.AccountInfo{
			AccountPublicInfo: generator.AccountPublicInfo{
				Address:   keycardData.WalletAddress,
				PublicKey: keycardData.WalletPublicKey,
			},
		}
		derivedAddresses[common.PathEIP1581Encryption] = generator.AccountInfo{
			AccountPublicInfo: generator.AccountPublicInfo{
				PublicKey: keycardData.EncryptionPublicKey,
			},
		}
	} else {
		genMasterAcc, err := generator.CreateAccountFromMnemonic(mnemonic, "")
		if err != nil {
			return nil, err
		}

		keyUID = genMasterAcc.KeyUID()
		masterAddress = genMasterAcc.Address().Hex()

		if !restoreAccount {
			customizationColorClock = 1
		}

		derivationPaths := []string{
			common.PathWalletRoot,
			common.PathEIP1581Root,
			common.PathEIP1581Chat,
			common.PathDefaultWalletAccount,
			common.PathEIP1581Encryption,
		}
		_, generatedDerivedAddresses, err := b.generateDerivedAddresses(genMasterAcc, derivationPaths)
		if err != nil {
			return nil, err
		}
		derivedAddresses = generatedDerivedAddresses

		walletXPub, err = generator.DeriveExtendedPublicKeyAtPath(mnemonic, "", common.PathWalletXPub)
		if err != nil {
			return nil, err
		}
	}

	if isKeycard {
		genChatAccount, err := generator.CreateAccountFromPrivateKey(derivedAddresses[common.PathEIP1581Chat].PrivateKey)
		if err != nil {
			return nil, err
		}

		coldWallet = accsmanagementtypes.ColdWalletTypeStatusKeycard
		chatPrivateKey = genChatAccount.PrivateKey()
		chatPublicKey = types.Hex2Bytes(genChatAccount.PublicKeyHex())

		request.Password = derivedAddresses[common.PathEIP1581Encryption].PublicKey
	} else {
		chatPublicKey = types.Hex2Bytes(derivedAddresses[common.PathEIP1581Chat].PublicKey)
	}

	settings, err := b.prepareSettings(request, mnemonic, keyUID, masterAddress, derivedAddresses, restoreAccount)
	if err != nil {
		return nil, errors.Wrap(err, "failed to prepare settings")
	}

	multiAccount, err := b.buildAccount(request, keyUID, customizationColorClock)
	if err != nil {
		return nil, err
	}
	multiAccount.ZeroOnboarded = request.ZeroOnboarded

	if multiAccount.Name == "" {
		multiAccount.Name = settings.Name
	}

	err = EnrichMultiAccountByPublicKey(multiAccount, chatPublicKey)
	if err != nil {
		return nil, err
	}

	nodeConfig, err := b.prepareConfig(request, keyUID, settings.InstallationID)
	if err != nil {
		return nil, errors.Wrap(err, "failed to prepare node config")
	}

	// Brand-new profiles use the DEK encryption scheme from the start
	if !envelope.Exists(b.rootDataDir, keyUID) && !b.appDBExists(keyUID) && !b.walletDBExists(keyUID) {
		dek, err := envelope.Generate()
		if err != nil {
			return nil, err
		}
		writeEnvelope := envelope.Write
		if request.ZeroOnboarded {
			writeEnvelope = envelope.WriteZeroOnboarded
		}
		if err := writeEnvelope(b.rootDataDir, keyUID, dek, request.Password, sqlite.ReducedKDFIterationsNumber); err != nil {
			return nil, err
		}
		// The DEK is known right here - prime the session cache so the login below resolves it
		// without unwrapping the envelope file we just wrote (a second scrypt derivation).
		b.primeSecretCacheWithDEK(keyUID, dek, request.Password, sqlite.ReducedKDFIterationsNumber)
		// High-entropy DEK needs no key stretching
		multiAccount.KDFIterations = sqlite.ReducedKDFIterationsNumber
	}

	err = b.ensureDBsOpened(*multiAccount, request.Password)
	if err != nil {
		return nil, err
	}

	if isKeycard {
		err = b.prepareForKeycard(request, multiAccount, nodeConfig)
		if err != nil {
			return nil, errors.Wrap(err, "failed to prepare for keycard")
		}

		keypairToStoreDirectly, err = b.prepareKeypair(request, keyUID, masterAddress, derivedAddresses, restoreAccount,
			walletXPub, coldWallet)
		if err != nil {
			return nil, errors.Wrap(err, "failed to prepare keypair")
		}
	} else {
		walletAccount := b.prepareWalletAccount(request)
		_, err := b.accountsManager.CreateKeypairFromMnemonicAndStore(mnemonic, request.Password, request.DisplayName,
			coldWallet, walletAccount, true, 0)
		if err != nil {
			return nil, err
		}
	}

	err = b.startNodeWithAccountAndInitialConfig(
		seq,
		multiAccount,
		request.Password,
		*settings,
		nodeConfig,
		keypairToStoreDirectly,
		chatPrivateKey,
	)

	return multiAccount, err
}

func (b *StatusBackend) StartNodeWithAccountAndInitialConfig(
	multiAccount *multiaccounts.Account,
	password string,
	settings settings.Settings,
	nodecfg *params.NodeConfig,
	keypair *accsmanagementtypes.Keypair,
	chatKey *ecdsa.PrivateKey,
) error {
	return b.startNodeWithAccountAndInitialConfig(0, multiAccount, password, settings, nodecfg, keypair, chatKey)
}

func (b *StatusBackend) startNodeWithAccountAndInitialConfig(
	acceptedSeq uint64,
	multiAccount *multiaccounts.Account,
	password string,
	settings settings.Settings,
	nodecfg *params.NodeConfig,
	keypair *accsmanagementtypes.Keypair,
	chatKey *ecdsa.PrivateKey,
) (err error) {
	err = b.ensureDBsOpened(*multiAccount, password)
	if err != nil {
		return err
	}

	var failing func(error) error
	if multiAccount.ZeroOnboarded {
		if err = b.saveZeroOnboardedAccount(*multiAccount); err != nil {
			return err
		}
		// The login ends only once the profile is discarded.
		discarded := false
		failing = func(cause error) error {
			discarded = true
			return b.discardZeroOnboardedProfile(multiAccount.KeyUID, cause)
		}
		defer func() {
			if err != nil && !discarded {
				err = failing(err)
			}
		}()
		if zeroOnboardedCreationFailHook != nil {
			if err = zeroOnboardedCreationFailHook(); err != nil {
				return err
			}
		}
	} else if err = b.SaveAccount(*multiAccount); err != nil {
		return err
	}

	err = b.saveKeypairAndSettings(settings, nodecfg, keypair)
	if err != nil {
		return err
	}

	err = b.startNodeWithAccountLogin(acceptedSeq, *multiAccount, password, nodecfg, chatKey, failing)
	if err != nil {
		b.logger.Error("start node with account and initial config", zap.Error(err))
		return err
	}

	return nil
}

func (b *StatusBackend) saveKeypairAndSettings(settings settings.Settings, nodecfg *params.NodeConfig, keypair *accsmanagementtypes.Keypair) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	accdb, err := accounts.NewDB(b.appDB)
	if err != nil {
		return err
	}
	err = accdb.CreateSettings(settings, *nodecfg)
	if err != nil {
		return err
	}

	if keypair != nil {
		return accdb.SaveOrUpdateKeypair(keypair)
	}

	return nil
}

func (b *StatusBackend) loadNodeConfig(inputNodeCfg *params.NodeConfig) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	conf, err := nodecfg.GetNodeConfigFromDB(b.appDB)
	if err != nil {
		return err
	}

	if inputNodeCfg != nil {
		// If an installationID is provided, we override it
		if conf != nil && conf.ShhextConfig.InstallationID != "" {
			inputNodeCfg.ShhextConfig.InstallationID = conf.ShhextConfig.InstallationID
		}

		conf, err = b.OverwriteNodeConfigValues(conf, inputNodeCfg)
		if err != nil {
			return err
		}
	}

	conf.RootDataDir = b.rootDataDir

	if _, err = os.Stat(conf.RootDataDir); os.IsNotExist(err) {
		if err := os.MkdirAll(conf.RootDataDir, os.ModePerm); err != nil {
			b.logger.Warn("failed to create data directory", zap.Error(err))
			return err
		}
	}

	b.config = conf

	if b.messagingBackend != "" {
		b.config.WakuV2Config.Backend = b.messagingBackend
	}

	if inputNodeCfg != nil && inputNodeCfg.RuntimeLogLevel != "" {
		b.config.LogLevel = inputNodeCfg.RuntimeLogLevel
	}

	return nil
}

func (b *StatusBackend) saveNodeConfig(n *params.NodeConfig) error {
	err := nodecfg.SaveNodeConfig(b.appDB, n)
	if err != nil {
		return err
	}
	return nil
}

func (b *StatusBackend) GetNodeConfig() (*params.NodeConfig, error) {
	return nodecfg.GetNodeConfigFromDB(b.appDB)
}

func (b *StatusBackend) startNode(config *params.NodeConfig) (err error) {
	b.logger.Info("status-go version details",
		zap.String("version", version.Version()),
		zap.String("commit", version.GitCommit()))
	b.logger.Debug("starting node with config", zap.Stringer("config", config))
	// Update config with some defaults.
	if err := config.UpdateWithDefaults(); err != nil {
		return err
	}

	// Updating node config
	b.config = config

	b.logger.Debug("updated config with defaults", zap.Stringer("config", config))

	// Start by validating configuration
	if err := config.Validate(); err != nil {
		return err
	}

	if err = b.statusNode.Start(config); err != nil {
		return
	}

	b.transactor.SetEthClientGetter(b.statusNode.RPCClient(), rpc.DefaultCallTimeout)

	signal.SendNodeStarted()

	if b.statusNode.WalletService() != nil {
		b.statusNode.WalletService().KeycardPairings().SetKeycardPairingsFile(config.KeycardPairingDataFile)
	}

	if b.prometheusMetrics != nil {
		b.prometheusMetrics.RegisterHandler("waku", b.wakuMetricsHandler())
	}

	if config.OTELConfig.Enabled {
		b.logger.Info("initializing OpenTelemetry tracer provider",
			zap.String("endpoint", config.OTELConfig.Endpoint),
			zap.Bool("insecure", config.OTELConfig.Insecure),
		)

		shutdownTracer, err := trace.InitProvider(context.Background(), trace.Config{
			ServiceName:  "status-go",
			OTLPEndpoint: config.OTELConfig.Endpoint,
			Insecure:     config.OTELConfig.Insecure,
		})
		if err != nil {
			return err
		}

		b.shutdownTasks = append(b.shutdownTasks, func() error { return shutdownTracer(context.Background()) })
	}

	signal.SendNodeReady()
	return nil
}

// StopNode stop Status node. Stopped node cannot be resumed.
func (b *StatusBackend) StopNode() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stopNode()
}

func (b *StatusBackend) stopNode() error {
	nodeRan, err := b.stopRunningNode()
	if nodeRan && !b.LocalPairingStateManager.IsPairing() {
		signal.SendNodeStopped()
	}
	return err
}

// stopRunningNode stops the node, if it runs, without sending node.stopped, and reports
// whether it ran. Called with b.mu held.
func (b *StatusBackend) stopRunningNode() (bool, error) {
	b.memRelease.stop()
	if b.statusNode == nil || !b.IsNodeRunning() {
		return false, nil
	}

	for _, task := range b.shutdownTasks {
		if err := task(); err != nil {
			b.logger.Error("shutdown task failed", zap.Error(err))
		}
	}
	b.shutdownTasks = []func() error{}

	return true, b.statusNode.Stop()
}

// RestartNode restart running Status node, fails if node is not running
func (b *StatusBackend) RestartNode() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.IsNodeRunning() {
		return node.ErrNoRunningNode
	}

	if err := b.stopNode(); err != nil {
		return err
	}

	return b.startNode(b.config)
}

// CallRPC executes public RPC requests on node's in-proc RPC server.
func (b *StatusBackend) CallInProcessRPC(inputJSON string) string {
	return b.statusNode.CallInProcessRPC(inputJSON)
}

// @deprecated
// SendTransaction creates a new transaction and waits until it's complete.
func (b *StatusBackend) SendTransaction(sendArgs wallettypes.SendTxArgs, password string) (hash types.Hash, err error) {
	return types.Hash{}, errors.New("method not supported")
}

func (b *StatusBackend) SendTransactionWithChainID(chainID uint64, sendArgs wallettypes.SendTxArgs, password string) (hash types.Hash, err error) {
	verifiedAccount, err := b.getVerifiedWalletAccount(sendArgs.From.String(), password)
	if err != nil {
		return hash, err
	}

	hash, _, err = b.transactor.SendTransactionWithChainID(chainID, sendArgs, -1, verifiedAccount)
	return hash, err
}

// @deprecated
func (b *StatusBackend) SendTransactionWithSignature(sendArgs wallettypes.SendTxArgs, sig []byte) (hash types.Hash, err error) {
	return types.Hash{}, errors.New("method not supported")
}

// @deprecated
// HashTransaction validate the transaction and returns new sendArgs and the transaction hash.
func (b *StatusBackend) HashTransaction(sendArgs wallettypes.SendTxArgs) (wallettypes.SendTxArgs, types.Hash, error) {
	return wallettypes.SendTxArgs{}, types.Hash{}, errors.New("method not supported")
}

// SignMessage checks the pwd vs the selected account and passes on the signParams
// to personalAPI for message signature
func (b *StatusBackend) SignMessage(rpcParams personal.SignParams) (types.HexBytes, error) {
	verifiedAccount, err := b.getVerifiedWalletAccount(rpcParams.Address, rpcParams.Password)
	if err != nil {
		return types.HexBytes{}, err
	}
	return b.signer.Sign(rpcParams, verifiedAccount)
}

// Recover calls the personalAPI to return address associated with the private
// key that was used to calculate the signature in the message
func (b *StatusBackend) Recover(rpcParams personal.RecoverParams) (types.Address, error) {
	return b.signer.Recover(rpcParams)
}

// SignTypedData accepts data and password. Gets verified account and signs typed data.
func (b *StatusBackend) SignTypedData(typed typeddata.TypedData, address string, password string) (types.HexBytes, error) {
	acc, err := b.getVerifiedWalletAccount(address, password)
	if err != nil {
		return types.HexBytes{}, err
	}
	chain := new(big.Int).SetUint64(b.StatusNode().Config().NetworkID)
	sig, err := typeddata.Sign(typed, acc.PrivateKey(), chain)
	if err != nil {
		return types.HexBytes{}, err
	}
	return sig, err
}

// SignTypedDataV4 accepts data and password. Gets verified account and signs typed data.
func (b *StatusBackend) SignTypedDataV4(typed signercore.TypedData, address string, password string) (types.HexBytes, error) {
	acc, err := b.getVerifiedWalletAccount(address, password)
	if err != nil {
		return types.HexBytes{}, err
	}
	chain := new(big.Int).SetUint64(b.StatusNode().Config().NetworkID)
	sig, err := typeddata.SignTypedDataV4(typed, acc.PrivateKey(), chain)
	if err != nil {
		return types.HexBytes{}, err
	}
	return types.HexBytes(sig), err
}

// HashTypedData generates the hash of TypedData.
func (b *StatusBackend) HashTypedData(typed typeddata.TypedData) (types.Hash, error) {
	chain := new(big.Int).SetUint64(b.StatusNode().Config().NetworkID)
	hash, err := typeddata.ValidateAndHash(typed, chain)
	if err != nil {
		return types.Hash{}, err
	}
	return types.Hash(hash), err
}

// HashTypedDataV4 generates the hash of TypedData.
func (b *StatusBackend) HashTypedDataV4(typed signercore.TypedData) (types.Hash, error) {
	chain := new(big.Int).SetUint64(b.StatusNode().Config().NetworkID)
	hash, err := typeddata.HashTypedDataV4(typed, chain)
	if err != nil {
		return types.Hash{}, err
	}
	return types.Hash(hash), err
}

func (b *StatusBackend) getVerifiedWalletAccount(address, password string) (*generator.Account, error) {
	return b.accountsManager.GetVerifiedWalletAccount(types.HexToAddress(address), password)
}

// PausableServices returns the list of services that can be individually paused/resumed.
func (b *StatusBackend) PausableServices() []node.PausableServiceInfo {
	if b.statusNode == nil {
		return nil
	}
	return b.statusNode.ServiceRegistry().ListPausable()
}

// PauseService pauses a single named service.
func (b *StatusBackend) PauseService(name string) error {
	if b.statusNode == nil {
		return nil
	}
	return b.statusNode.ServiceRegistry().Pause(name)
}

// ResumeService resumes a single named service.
func (b *StatusBackend) ResumeService(name string) error {
	if b.statusNode == nil {
		return nil
	}
	return b.statusNode.ServiceRegistry().Resume(name)
}

// PauseServices pauses a list of named services, collecting any errors.
func (b *StatusBackend) PauseServices(names []string) error {
	if b.statusNode == nil {
		return nil
	}

	if rpcClient := b.statusNode.RPCClient(); rpcClient != nil {
		rpcClient.SetPaused(true)
	}
	// Clients pause every service when the app goes to the background; a
	// partial pause, for a test or one service, is not that.
	defer func() { traffic.Default.SetBackground(b.statusNode.ServiceRegistry().AllPaused()) }()

	err := b.statusNode.ServiceRegistry().PauseMultiple(names)
	if platform.IsMobilePlatform() && b.statusNode.ServiceRegistry().AllPaused() {
		b.memRelease.releaseNow()
	}
	return err
}

// ResumeServices resumes a list of named services, collecting any errors.
func (b *StatusBackend) ResumeServices(names []string) error {
	if b.statusNode == nil {
		return nil
	}

	if rpcClient := b.statusNode.RPCClient(); rpcClient != nil {
		rpcClient.SetPaused(false)
	}
	defer func() { traffic.Default.SetBackground(b.statusNode.ServiceRegistry().AllPaused()) }()

	return b.statusNode.ServiceRegistry().ResumeMultiple(names)
}

func (b *StatusBackend) StopLocalNotifications() error {
	if b.statusNode == nil {
		return nil
	}
	return b.statusNode.StopLocalNotifications()
}

func (b *StatusBackend) StartLocalNotifications() error {
	if b.statusNode == nil {
		return nil
	}
	return b.statusNode.StartLocalNotifications()

}

// Logout clears whisper identities.
func (b *StatusBackend) Logout() error {
	_, err := b.logout(false, false)
	return err
}

// logoutKeepingLoginState is the re-encryption's internal logout: the session continues
// across the node restart, so no other login is accepted meanwhile.
func (b *StatusBackend) logoutKeepingLoginState() error {
	_, err := b.logout(false, true)
	return err
}

// LogoutAndAdvanceSignalEpoch is the client-requested logout: once the old session is
// torn down it starts a new signal epoch, so the client can drop signals of the old
// session it receives late. Internal logouts (re-encryption, pairing) keep the epoch
// because the client session continues across them.
//
// It returns the epoch this logout started, also when it fails: the teardown has begun
// by then, so the old session's late signals must not pass as the next one's.
func (b *StatusBackend) LogoutAndAdvanceSignalEpoch() (uint64, error) {
	return b.logout(true, false)
}

// logout returns the signal epoch the backend continues in.
func (b *StatusBackend) logout(advanceSignalEpoch, keepLoginState bool) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.logoutLocked(advanceSignalEpoch, keepLoginState)
}

// logoutLocked is logout with b.mu held.
func (b *StatusBackend) logoutLocked(advanceSignalEpoch, keepLoginState bool) (uint64, error) {
	b.logger.Debug("logging out")

	// node.stopped is the old session's last signal; everything the re-initialized
	// backend emits below belongs to the new epoch.
	_, err := b.stopSession(false)
	if !keepLoginState {
		b.loginState.logOut()
	}
	epoch := signal.Epoch()
	if advanceSignalEpoch {
		epoch = signal.AdvanceEpoch()
	}
	if err != nil {
		return epoch, err
	}
	return epoch, b.reinitialize()
}

// tearDownLoggedOutSession closes the databases, node, account and profile secret a
// login or node restart opened for a session logged out meanwhile, and reports whether a
// node ran. It keeps the setup the client made after its logout: the keystore root, the
// media server (its port is in the image URLs the client has) and the pairing state. It
// sends no node.stopped: the caller does once the next login can begin.
func (b *StatusBackend) tearDownLoggedOutSession() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	nodeRan, err := b.stopSession(true)
	if err == nil && loggedOutTeardownHook != nil {
		err = loggedOutTeardownHook()
	}
	// Read after the stop: an InitializeApplication meanwhile replaces the old node's
	// media server, and the client has the new one's image URLs.
	var mediaOptions node.MediaServerOptions
	var mediaServer *media.Server
	if b.statusNode != nil {
		mediaOptions = b.statusNode.MediaServerOptions()
		mediaServer = b.statusNode.MediaServer()
	} else if b.pendingMediaServerOptions != nil {
		mediaOptions = *b.pendingMediaServerOptions
	}
	if loggedOutTeardownMediaReadHook != nil {
		loggedOutTeardownMediaReadHook()
	}
	if err == nil {
		err = b.reinitializeKeepingClientSetup(mediaOptions, mediaServer)
	}
	if err != nil {
		b.logger.Error("failed to tear down a logged out session", zap.Error(err))
		b.recoverFromFailedTeardown(mediaOptions)
	}
	return nodeRan
}

// loggedOutTeardownHook, when set (tests only), runs in tearDownLoggedOutSession once the
// session is stopped and before the node is replaced. An error fails the teardown there.
var loggedOutTeardownHook func() error

// loggedOutTeardownMediaReadHook, when set (tests only), runs in tearDownLoggedOutSession
// once it read the media server setup it keeps for the next node.
var loggedOutTeardownMediaReadHook func()

// recoverFromFailedTeardown leaves a failed teardown with no account, closed databases
// and a fresh node, so the next login can run. Called with b.mu held.
func (b *StatusBackend) recoverFromFailedTeardown(mediaOptions node.MediaServerOptions) {
	b.account = nil
	if b.statusNode != nil {
		if err := b.statusNode.StopMediaServer(); err != nil {
			b.logger.Error("failed to stop a logged out session's media server", zap.Error(err))
		}
	}
	if err := b.closeDBs(); err != nil {
		b.logger.Error("failed to close a logged out session's databases", zap.Error(err))
	}
	if err := b.reinitializeKeepingClientSetup(mediaOptions, nil); err != nil {
		b.logger.Error("failed to re-initialize after a failed teardown", zap.Error(err))
	}
}

// reinitialize brings the backend back to its logged-out setup. Called with b.mu held.
func (b *StatusBackend) reinitialize() error {
	if err := b.switchToPreLoginLog(); err != nil {
		return err
	}
	// re-initialize the node, at some point we should better manage the lifecycle
	if err := b.initialize(); err != nil {
		return err
	}
	if err := b.statusNode.StartMediaServerWithoutDB(); err != nil {
		b.logger.Error("failed to start media server without app db", zap.Error(err))
		return err
	}
	return nil
}

// reinitializeKeepingClientSetup brings the backend back to its logged-out setup,
// keeping the keystore root, the pairing state, the media server options and mediaServer,
// when set. The node is set up before StatusNode returns it, so a client calling in
// meanwhile keeps getting the old node and its media server. Called with b.mu held.
func (b *StatusBackend) reinitializeKeepingClientSetup(mediaOptions node.MediaServerOptions, mediaServer *media.Server) error {
	if err := b.switchToPreLoginLog(); err != nil {
		return err
	}

	oldNode := b.statusNode
	err := b.initializeNode(func(n *node.StatusNode, accountsManager *accsmanagement.AccountsManager) error {
		accountsManager.SetRootDataDir(b.rootDataDir)
		n.SetMediaServerOptions(mediaOptions.Address, mediaOptions.EnableTLS, mediaOptions.AdvertizeHost, mediaOptions.AdvertizePort)
		if mediaServer == nil {
			if err := n.StartMediaServerWithoutDB(); err != nil {
				b.logger.Error("failed to start media server without app db", zap.Error(err))
				return err
			}
			return nil
		}
		// A paused UI stopped it, and the new node has no registry to resume it.
		if err := mediaServer.Start(); err != nil {
			b.logger.Error("failed to restart the kept media server", zap.Error(err))
			return err
		}
		// The old session's readers hold its communities manager.
		mediaServer.SetCommunityReaders(media.CommunityReaders{})
		n.AttachMediaServer(mediaServer)
		return nil
	})
	if err != nil {
		return err
	}
	if oldNode != nil && mediaServer != nil {
		if s := oldNode.DetachMediaServer(); s != nil && s != mediaServer {
			if err := s.Stop(); err != nil {
				b.logger.Error("failed to stop a replaced media server", zap.Error(err))
			}
		}
	}
	return nil
}

// stopSession tears down the logged-in session: the account, the node, the media
// server and the databases, and reports whether a node ran. keepMediaServer keeps the
// stopped node with its media server and sends no node.stopped. Called with b.mu held.
func (b *StatusBackend) stopSession(keepMediaServer bool) (nodeRan bool, err error) {
	b.memRelease.stop()
	b.AccountsManager().Logout()
	b.account = nil
	b.clearProfileSecretCache()

	if b.statusNode != nil {
		if b.statusNode.IsRunning() {
			nodeRan = true
			if err := b.statusNode.Stop(); err != nil {
				return nodeRan, err
			}
		}
		if !keepMediaServer {
			if err := b.statusNode.StopMediaServer(); err != nil {
				return nodeRan, err
			}
			b.setStatusNode(nil)
		}
	}

	if err := b.closeDBs(); err != nil {
		return nodeRan, err
	}

	if !keepMediaServer && !b.LocalPairingStateManager.IsPairing() {
		signal.SendNodeStopped()
	}
	return nodeRan, nil
}

// switchToPreLoginLog switches to global pre-login logging settings.
// This log is profile-independent and should be enabled by default,
// including in release builds, to help diagnose login issues.
// related issue: https://github.com/status-im/status-mobile/issues/21501
func (b *StatusBackend) switchToPreLoginLog() error {
	_ = logutils.ZapLogger().Sync()
	return logutils.OverrideRootLoggerWithConfig(b.preLoginLogConfig.ConvertToLogSettings())
}

func (b *StatusBackend) closeDBs() error {
	err := b.closeWalletDB()
	if err != nil {
		return err
	}
	return b.closeAppDB()
}

func (b *StatusBackend) closeAppDB() error {
	if b.appDB != nil {
		err := b.appDB.Close()
		if err != nil {
			return err
		}
		b.appDB = nil
		return nil
	}
	return nil
}

func (b *StatusBackend) closeWalletDB() error {
	if b.walletDB != nil {
		err := b.walletDB.Close()
		if err != nil {
			return err
		}
		b.walletDB = nil
	}
	return nil
}

// SelectAccount selects current wallet and chat accounts, by verifying that each address has corresponding account which can be decrypted
// using provided password. Once verification is done, the decrypted chat key is injected into Whisper (as a single identity,
// all previous identities are removed).
func (b *StatusBackend) SelectAccount(loginParams LoginParams, privateKey *ecdsa.PrivateKey) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	err := b.accountsManager.SetChatAccountWithProfileKeypair(loginParams.ChatAddress, loginParams.Password, privateKey, loginParams.ProfileKeypair)
	if err != nil {
		return err
	}

	if loginParams.MultiAccount != nil {
		b.account = loginParams.MultiAccount
	}

	if err := b.initProtocol(); err != nil {
		return err
	}

	if err = b.statusNode.StartLocalBackup(); err != nil {
		return err
	}

	return nil
}

// GetActiveAccount returns a copy, so callers can read it while the session account changes.
func (b *StatusBackend) GetActiveAccount() (*multiaccounts.Account, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.account == nil {
		return nil, errors.New("master key account is nil in the StatusBackend")
	}

	acc := *b.account
	return &acc, nil
}

func (b *StatusBackend) LocalPairingStarted() error {
	if b.account == nil {
		return errors.New("master key account is nil in the StatusBackend")
	}

	accountDB, err := accounts.NewDB(b.appDB)
	if err != nil {
		return err
	}

	return accountDB.MnemonicWasShown()
}

func (b *StatusBackend) initProtocol() error {
	st := b.statusNode.WakuV2ExtService()
	if st == nil {
		return nil
	}
	chatAccount, err := b.accountsManager.SelectedChatAccount()
	if err != nil {
		return err
	}
	identity := chatAccount.PrivateKey()
	// Called under b.mu. The messenger keeps the session account itself and updates its name and color in place.
	acc := b.account
	if acc == nil {
		return errors.New("master key account is nil in the StatusBackend")
	}
	params := ext.InitProtocolParams{
		Identity:               identity,
		AppDB:                  b.appDB,
		WalletDB:               b.walletDB,
		HTTPServer:             b.statusNode.MediaServer(),
		MultiAccountDB:         b.multiaccountsDB,
		Account:                acc,
		AccountsManager:        b.accountsManager,
		RPCClient:              b.statusNode.RPCClient(),
		WalletService:          b.statusNode.WalletService(),
		CommunityTokensService: b.statusNode.CommunityTokensService(),
		AccountsPublisher:      b.statusNode.AccountsPublisher(),
		TimeSource:             b.statusNode.TimeSource(),
		MetricsEnabled:         b.prometheusMetrics != nil,
		TokenManager:           NewCommunitiesTokenManager(b.statusNode.TokenManager()),
		TokenBalanceManager:    NewCommunitiesTokenBalanceManager(b.statusNode.TokenBalancesFetcher(), b.statusNode.TokenBalancesStorage()),
		NetworkManager:         NewCommunitiesNetworkManager(b.statusNode.NetworkManager()),
	}
	err = st.InitProtocol(params)
	if err != nil {
		return err
	}

	messenger := st.Messenger()
	b.statusNode.AccountService().Init(messenger, acc)
	// Init chat service
	accDB, err := accounts.NewDB(b.appDB)
	if err != nil {
		return err
	}
	b.statusNode.ChatService(accDB).Init(messenger)
	b.statusNode.EnsService().Init(messenger.SyncEnsNamesWithDispatchMessage)
	b.statusNode.CommunityTokensService().Init(messenger)
	b.statusNode.SharedUrlsService().SetDataProvider(nodeadapters.NewSharedUrlsMessengerAdapter(messenger))
	if b.statusNode.NewsFeedService() != nil {
		b.statusNode.NewsFeedService().SetActivityCenter(nodeadapters.NewNewsFeedActivityCenterAdapter(messenger))
	}
	previewProvider := nodeadapters.NewLinkPreviewMessengerAdapter(messenger)
	b.statusNode.LinkPreviewService().SetStatusDataProvider(previewProvider)
	messenger.SetThreadLinkPreviewResolver(previewProvider.ResolveThreadPreview)

	return nil
}

func (b *StatusBackend) InstallationID() string {
	m := b.Messenger()
	if m != nil {
		return m.InstallationID()
	}
	return ""
}

func (b *StatusBackend) KeyUID() string {
	m := b.Messenger()
	if m != nil {
		return m.KeyUID()
	}
	return ""
}

// ExtractGroupMembershipSignatures extract signatures from tuples of content/signature
func (b *StatusBackend) ExtractGroupMembershipSignatures(signaturePairs [][2]string) ([]string, error) {
	return crypto.ExtractSignatures(signaturePairs)
}

// SignGroupMembership signs a piece of data containing membership information
func (b *StatusBackend) SignGroupMembership(content string) (string, error) {
	selectedChatAccount, err := b.accountsManager.SelectedChatAccount()
	if err != nil {
		return "", err
	}

	return crypto.SignStringAsHex(content, selectedChatAccount.PrivateKey())
}

func (b *StatusBackend) Messenger() *protocol.Messenger {
	statusNode := b.StatusNode()
	if statusNode != nil {
		accountService := statusNode.AccountService()
		if accountService != nil {
			return accountService.GetMessenger()
		}
	}
	return nil
}

// SignHash exposes vanilla ECDSA signing for signing a message for Swarm
func (b *StatusBackend) SignHash(hexEncodedHash string) (string, error) {
	hash, err := hexutil.Decode(hexEncodedHash)
	if err != nil {
		return "", fmt.Errorf("SignHash: could not unmarshal the input: %v", err)
	}

	chatAccount, err := b.accountsManager.SelectedChatAccount()
	if err != nil {
		return "", fmt.Errorf("SignHash: could not select account: %v", err.Error())
	}

	signature, err := ethcrypto.Sign(hash, chatAccount.PrivateKey())
	if err != nil {
		return "", fmt.Errorf("SignHash: could not sign the hash: %v", err)
	}

	hexEncodedSignature := types.EncodeHex(signature)
	return hexEncodedSignature, nil
}

func (b *StatusBackend) SwitchFleet(fleet string, conf *params.NodeConfig) error {
	if b.appDB == nil {
		return ErrDBNotAvailable
	}

	if conf != nil && (conf.WalletConfig.EFPBaseURL == "" || conf.WakuV2Config.Backend == "") {
		saved, err := nodecfg.GetNodeConfigFromDB(b.appDB)
		if err != nil {
			return err
		}
		if saved != nil {
			if conf.WalletConfig.EFPBaseURL == "" {
				conf.WalletConfig.EFPBaseURL = saved.WalletConfig.EFPBaseURL
			}
			if conf.WakuV2Config.Backend == "" {
				conf.WakuV2Config.Backend = saved.WakuV2Config.Backend
			}
		}
	}

	accountDB, err := accounts.NewDB(b.appDB)
	if err != nil {
		return err
	}

	err = accountDB.SaveSetting("fleet", fleet)
	if err != nil {
		return err
	}

	err = nodecfg.SaveNodeConfig(b.appDB, conf)
	if err != nil {
		return err
	}

	return nil
}

func (b *StatusBackend) getAppDBPath(keyUID string) (string, error) {
	if len(b.rootDataDir) == 0 {
		return "", errors.New("root datadir wasn't provided")
	}

	return filepath.Join(b.rootDataDir, fmt.Sprintf("%s-v4.db", keyUID)), nil
}

func (b *StatusBackend) getWalletDBPath(keyUID string) (string, error) {
	if len(b.rootDataDir) == 0 {
		return "", errors.New("root datadir wasn't provided")
	}

	return filepath.Join(b.rootDataDir, fmt.Sprintf("%s-wallet.db", keyUID)), nil
}

// SetMessagingBackend makes backend the messaging backend of every login,
// whatever the profile's setting. An empty backend clears it.
func (b *StatusBackend) SetMessagingBackend(backend string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.messagingBackend = backend
}

func (b *StatusBackend) SetSentryDSN(dsn string) {
	b.sentryDSN = dsn
}

func (b *StatusBackend) EnablePanicReporting() error {
	return sentry.Init(
		sentry.WithDSN(b.sentryDSN),
		sentry.WithDefaultContext(),
	)
}

func (b *StatusBackend) DisablePanicReporting() error {
	return sentry.Close()
}

func (b *StatusBackend) TogglePanicReporting(enabled bool) error {
	if enabled {
		return b.EnablePanicReporting()
	}
	return b.DisablePanicReporting()
}

func (b *StatusBackend) SetProfileLogLevel(level string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	err := nodecfg.SetLogLevel(b.appDB, level)
	if err != nil {
		return err
	}
	b.config.LogLevel = level

	return logutils.OverrideRootLoggerWithConfig(b.config.ProfileLogSettings())
}

func (b *StatusBackend) SetLogNamespaces(namespaces string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	err := nodecfg.SetLogNamespaces(b.appDB, namespaces)
	if err != nil {
		return err
	}
	b.config.LogNamespaces = namespaces

	return logutils.OverrideRootLoggerWithConfig(b.config.ProfileLogSettings())
}

func (b *StatusBackend) SetProfileLogEnabled(enabled bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	err := nodecfg.SetLogEnabled(b.appDB, enabled)
	if err != nil {
		return err
	}
	b.config.LogEnabled = enabled

	return logutils.OverrideRootLoggerWithConfig(b.config.ProfileLogSettings())
}

func (b *StatusBackend) SetProfileLogMaxBackups(count uint) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	err := nodecfg.SetMaxLogBackups(b.appDB, count)
	if err != nil {
		return err
	}
	b.config.LogMaxBackups = int(count)

	return logutils.OverrideRootLoggerWithConfig(b.config.ProfileLogSettings())
}

func (b *StatusBackend) SetPreLoginLogEnabled(enabled bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.preLoginLogConfig.SetEnabled(enabled)
	return logutils.OverrideRootLoggerWithConfig(b.preLoginLogConfig.ConvertToLogSettings())
}

func (b *StatusBackend) SetPreLoginLogLevel(level string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.preLoginLogConfig.SetLevel(level); err != nil {
		return err
	}
	return logutils.OverrideRootLoggerWithConfig(b.preLoginLogConfig.ConvertToLogSettings())
}

func (b *StatusBackend) wakuMetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b.StatusNode() == nil {
			b.logger.Error("failed to get waku metrics: StatusNode is nil")
			return
		}

		if b.StatusNode().WakuV2ExtService() == nil {
			b.logger.Error("failed to get waku metrics: WakuV2ExtService is nil")
			return
		}

		wakuMetrics := b.StatusNode().WakuV2ExtService().Metrics()
		if wakuMetrics != "" {
			_, err := w.Write([]byte(wakuMetrics))

			if err != nil {
				b.logger.Error("failed to write waku metrics", zap.Error(err))
			}
		}
	})
}
