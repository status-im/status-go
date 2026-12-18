package token

//go:generate go tool mockgen -source=token.go -destination=mock/token/tokenmanager.go

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"golang.org/x/exp/maps"

	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/pkg/services/wallet/token/tklmanager"
	types "github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/event"

	"github.com/status-im/status-go/internal/contracts"
	"github.com/status-im/status-go/internal/contracts/snt"
	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/pausable"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/pkg/pubsub"
	"github.com/status-im/status-go/pkg/services/accounts/accountsevent"
	"github.com/status-im/status-go/pkg/services/communitytokens/communitytokensdatabase"
	"github.com/status-im/status-go/pkg/services/networks"
	walletcommon "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/community"
	defaulttokenlists "github.com/status-im/status-go/pkg/services/wallet/token/local-token-lists/default-lists"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

const (
	remoteListOfTokenListsID = "status-list-of-token-lists" // #nosec G101
	// #nosec G101
	remoteListOfTokenLists = "https://prod.market.status.im/static/lists.json"

	communityTokenListName   = "Community tokens"
	communityTokenListSource = "local"
)

type ReceivedToken struct {
	tokentypes.Token
	Amount  float64     `json:"amount"`
	TxHash  common.Hash `json:"txHash"`
	IsFirst bool        `json:"isFirst"`
}

type CommunityTokenImageBuilder interface {
	MakeCommunityTokenImagesURL(communityID string, chainID uint64, symbol string) string
}

type ManagerInterface interface {
	GetTokenByChainAddress(chainID uint64, address common.Address) (*tokentypes.Token, error)
	GetTokensByChainAddresses(ids []types.ChainAddress) ([]*tokentypes.Token, error)
	GetChainTokens(chainIDs []uint64, dst []tokentypes.ChainToken) ([]tokentypes.ChainToken, error)
	GetTokensByKeys(tokenKeys []string) ([]*tokentypes.Token, error)
	GetCachedBalances() (map[common.Address][]tokentypes.StorageToken, error)
	CacheBalances(balances map[common.Address][]tokentypes.StorageToken) error
	FindOrCreateTokenByAddress(ctx context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error)
	MarkAsPreviouslyOwnedToken(token *tokentypes.Token, owner common.Address) (bool, error)
}

// Manager is used for accessing token store. It changes the token store based on overridden tokens
type Manager struct {
	// The backend session the manager runs in; its signals are sent in it.
	signalSession              signal.Session
	walletDB                   *sql.DB
	settings                   *settings.Database
	ethClientGetter            rpc.EthClientGetter
	ContractMaker              *contracts.ContractMaker
	networkManager             networks.ManagerInterface
	communityTokensDB          *communitytokensdatabase.Database
	communityManager           *community.Manager
	communityTokenImageBuilder CommunityTokenImageBuilder
	walletFeed                 *event.Feed
	accountsDB                 *accounts.Database
	accountsPublisher          *pubsub.Publisher
	tokenBalancesStorage       balanceStorage
	// readContractMetadata reads the name, symbol and decimals of a community token from its contract.
	readContractMetadata func(ctx context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error)

	tokensManager *tklmanager.Manager

	stopCh      chan struct{}
	lifecycleMu sync.Mutex
	workers     sync.WaitGroup
	stopped     bool // Stop is terminal; a new node/profile constructs a new Manager.
}

// CataloguePausable exposes the refresh scheduler to the node registry.
func (tm *Manager) CataloguePausable() pausable.Pausable {
	return tm.tokensManager
}

func NewTokenManager(
	walletDB *sql.DB,
	ethClientGetter rpc.EthClientGetter,
	communityManager *community.Manager,
	networkManager networks.ManagerInterface,
	appDB *sql.DB,
	communityTokenImageBuilder CommunityTokenImageBuilder,
	walletFeed *event.Feed,
	accountsPublisher *pubsub.Publisher,
	accountsDB *accounts.Database,
	autoRefreshInterval time.Duration,
	autoRefreshCheckInterval time.Duration,
) (*Manager, error) {
	maker := contracts.NewContractMaker(ethClientGetter)

	settings, err := settings.MakeNewDB(appDB)
	if err != nil {
		return nil, err
	}

	lastTokensUpdate, err := settings.LastTokensUpdate()
	if err != nil {
		return nil, err
	}

	manager := &Manager{
		signalSession:              signal.CurrentSession(),
		walletDB:                   walletDB,
		settings:                   settings,
		ethClientGetter:            ethClientGetter,
		ContractMaker:              maker,
		networkManager:             networkManager,
		communityManager:           communityManager,
		communityTokensDB:          communitytokensdatabase.NewCommunityTokensDatabase(appDB),
		communityTokenImageBuilder: communityTokenImageBuilder,
		walletFeed:                 walletFeed,
		accountsPublisher:          accountsPublisher,
		accountsDB:                 accountsDB,
		tokenBalancesStorage:       balanceStorage{walletDB: walletDB},
	}
	manager.readContractMetadata = manager.readCommunityTokenMetadata

	enabledChains, err := getEnabledChains(networkManager)
	if err != nil {
		return nil, err
	}

	tokensManager, err := newTKLRefreshManager(manager, enabledChains, lastTokensUpdate, nil, autoRefreshInterval, autoRefreshCheckInterval)
	if err != nil {
		logutils.ZapLogger().Error("Failed to create token lists manager", zap.Error(err))
		return nil, err
	}

	manager.tokensManager = tokensManager

	return manager, nil

}

func getEnabledChains(networkManager networks.ManagerInterface) ([]uint64, error) {
	if networkManager == nil {
		return walletcommon.AllChainIDsAsUint64(), nil
	}

	enabledNetworks, err := networkManager.GetActiveNetworks()
	if err != nil {
		return nil, err
	}
	enabledChains := make([]uint64, 0)
	for _, network := range enabledNetworks {
		enabledChains = append(enabledChains, network.ChainID)
	}
	return enabledChains, nil
}

func initialListProviderFromEmbedded(id string) ([]byte, error) {
	var data []byte

	switch id {
	case walletcommon.StatusTokenListID:
		data = defaulttokenlists.StatusTokenList.JsonData
	case walletcommon.UniswapTokenListID:
		data = defaulttokenlists.UniswapTokenList.JsonData
	case walletcommon.CoingeckoEthereumTokenListID:
		data = defaulttokenlists.CoingeckoEthereumTokenList.JsonData
	case walletcommon.CoingeckoOptimismTokenListID:
		data = defaulttokenlists.CoingeckoOptimismTokenList.JsonData
	case walletcommon.CoingeckoArbitrumTokenListID:
		data = defaulttokenlists.CoingeckoArbitrumTokenList.JsonData
	case walletcommon.CoingeckoBSCTokenListID:
		data = defaulttokenlists.CoingeckoBscTokenList.JsonData
	case walletcommon.CoingeckoBaseTokenListID:
		data = defaulttokenlists.CoingeckoBaseTokenList.JsonData
	case walletcommon.CoingeckoLineaTokenListID:
		data = defaulttokenlists.CoingeckoLineaTokenList.JsonData
	default:
		return nil, fmt.Errorf("initial token list %q not found", id)
	}

	if len(data) == 0 {
		return nil, fmt.Errorf("initial token list %q is empty", id)
	}
	return data, nil
}

func initialListIDsFromEmbedded() []string {
	return maps.Keys(defaulttokenlists.TokensSources)
}

func (tm *Manager) Start(ctx context.Context) error {
	tm.lifecycleMu.Lock()
	defer tm.lifecycleMu.Unlock()
	if tm.stopped {
		return errors.New("token manager is stopped")
	}
	if tm.stopCh != nil {
		return nil
	}
	stopCh := make(chan struct{})
	if err := tm.startTokenLists(ctx); err != nil {
		return err
	}
	tm.stopCh = stopCh
	tm.startAccountsWatcher(stopCh)
	tm.startNetworksWatcher(stopCh)
	return nil
}

func (tm *Manager) startTokenLists(ctx context.Context) error {
	thirdpartyServicesEnabled, err := tm.settings.ThirdpartyServicesEnabled()
	if err != nil {
		logutils.ZapLogger().Error("failed to get if thirdparty services are enabled", zap.Error(err))
		return err
	}
	autoRefreshEnabled, err := tm.settings.AutoRefreshTokensEnabled()
	if err != nil {
		logutils.ZapLogger().Error("failed to get auto refresh tokens enabled", zap.Error(err))
		return err
	}

	autoRefresh := thirdpartyServicesEnabled && autoRefreshEnabled
	if err := tm.tokensManager.SetNetworkAllowed(thirdpartyServicesEnabled); err != nil {
		return err
	}
	return tm.tokensManager.Start(ctx, autoRefresh, nil)
}

func (tm *Manager) startAccountsWatcher(stopCh <-chan struct{}) {
	if tm.accountsPublisher == nil || tm.accountsDB == nil {
		return
	}

	ch, unsubFn := pubsub.Subscribe[accountsevent.AccountsRemovedEvent](tm.accountsPublisher, 10)
	tm.workers.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer tm.workers.Done()
		defer unsubFn()
		for {
			select {
			case <-stopCh:
				return
			case event, ok := <-ch:
				if !ok {
					return
				}
				tm.onAccountsRemoved(event.Accounts)
			}
		}
	}()
}

func (tm *Manager) startNetworksWatcher(stopCh <-chan struct{}) {
	if tm.networkManager == nil {
		return
	}

	ch, unsubFn := pubsub.Subscribe[networks.EventActiveNetworksChanged](tm.networkManager.GetPublisher(), 10)

	tm.workers.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer tm.workers.Done()
		defer unsubFn()
		for {
			select {
			case <-stopCh:
				return
			case _, ok := <-ch:
				if !ok {
					return
				}
				tm.onActiveNetworksChanged()
			}
		}
	}()
}

func (tm *Manager) onActiveNetworksChanged() {
	enabledChains, err := getEnabledChains(tm.networkManager)
	if err != nil {
		logutils.ZapLogger().Error("failed to get enabled chains", zap.Error(err))
		return
	}

	err = tm.tokensManager.SetChains(enabledChains)
	if err != nil {
		logutils.ZapLogger().Error("failed to set chains", zap.Error(err))
	}
}

func (tm *Manager) Stop() {
	tm.lifecycleMu.Lock()
	defer tm.lifecycleMu.Unlock()
	if tm.stopped {
		return
	}
	tm.stopped = true
	if tm.stopCh != nil {
		close(tm.stopCh)
		tm.stopCh = nil
	}
	if tm.tokensManager != nil {
		if err := tm.tokensManager.Stop(); err != nil {
			logutils.ZapLogger().Error("failed to stop token catalogue", zap.Error(err))
		}
	}
	tm.workers.Wait()
}

func (tm *Manager) GetTokenByChainAddress(chainID uint64, address common.Address) (*tokentypes.Token, error) {
	// Native-token aliases resolve to the canonical zero-address native token
	if token, ok := tm.tokensManager.GetTokenByChainAddress(chainID, address); ok {
		return &tokentypes.Token{Token: token}, nil
	}

	// search in the custom tokens
	communityToken, err := tm.getCustomByChainAddress(true, chainID, address)
	if err != nil {
		return nil, err
	}
	return communityToken, nil
}

// GetTokensByChainAddresses is a batch GetTokenByChainAddress: the result is
// aligned with ids and nil where neither the catalogue nor a custom token matches.
// A custom-token read error only leaves the catalogue misses nil.
func (tm *Manager) GetTokensByChainAddresses(ids []types.ChainAddress) ([]*tokentypes.Token, error) {
	found := tm.tokensManager.GetTokensByChainAddresses(ids)
	result := make([]*tokentypes.Token, len(ids))
	var customs []*tokentypes.Token
	customsLoaded := false
	for i, token := range found {
		if token != nil {
			result[i] = &tokentypes.Token{Token: token}
			continue
		}
		if !customsLoaded {
			var err error
			if customs, err = tm.GetCustoms(true); err != nil {
				logutils.ZapLogger().Error("failed to get custom tokens", zap.Error(err))
			}
			customsLoaded = true
		}
		for _, custom := range customs {
			if custom.Address == ids[i].Address && custom.ChainID == ids[i].ChainID {
				result[i] = custom
				break
			}
		}
	}
	return result, nil
}

func (tm *Manager) GetTokensByKeys(tokenKeys []string) ([]*tokentypes.Token, error) {
	wsdkTokens, err := tm.tokensManager.GetTokensByKeys(tokenKeys)
	if err != nil {
		return nil, err
	}

	tokens := make([]*tokentypes.Token, 0)
	for _, token := range wsdkTokens {
		tokens = append(tokens, &tokentypes.Token{Token: token})
	}

	communityTokens, err := tm.GetCustoms(true)
	if err != nil {
		return nil, err
	}
	for _, token := range communityTokens {
		if !slices.Contains(tokenKeys, token.Key()) {
			continue
		}
		tokens = append(tokens, token)
	}

	return tokens, nil
}

// GetTokensByGroupKeys returns the tokens of the given token groups. A token's
// group key is its cross-chain id, or its token key when it has none; keys match
// exactly (case-sensitive). Each group's tokens are in GetAllTokens order; the
// order across groups is unspecified.
func (tm *Manager) GetTokensByGroupKeys(groupKeys []string) ([]*tokentypes.Token, error) {
	tokens := make([]*tokentypes.Token, 0)
	keys := make(map[string]struct{}, len(groupKeys))
	uniqueKeys := make([]string, 0, len(groupKeys))
	hasTokenKey := false
	for _, key := range groupKeys {
		if _, ok := keys[key]; ok || key == "" {
			continue
		}
		keys[key] = struct{}{}
		uniqueKeys = append(uniqueKeys, key)
		if !hasTokenKey {
			_, _, hasTokenKey = types.ChainAndAddressFromTokenKey(key)
		}
	}
	if len(uniqueKeys) == 0 {
		return tokens, nil
	}
	inGroups := func(token *tokentypes.Token) bool {
		key := token.CrossChainID
		if strings.TrimSpace(key) == "" {
			key = token.Key()
		}
		_, ok := keys[key]
		return ok
	}

	catalogueTokens := tm.tokensManager.GetTokensByCrossChainIDsAndKeys(uniqueKeys)
	seen := make(map[string]struct{}, len(catalogueTokens))
	for _, wsdkToken := range catalogueTokens {
		token := &tokentypes.Token{Token: wsdkToken}
		if _, ok := seen[token.Key()]; ok || !inGroups(token) {
			continue
		}
		seen[token.Key()] = struct{}{}
		tokens = append(tokens, token)
	}

	if !hasTokenKey {
		return tokens, nil
	}
	communityTokens, err := tm.GetCustoms(true)
	if err != nil {
		logutils.ZapLogger().Error("failed to get custom tokens", zap.Error(err))
		return tokens, nil
	}
	for _, token := range communityTokens {
		if inGroups(token) {
			tokens = append(tokens, token)
		}
	}

	return tokens, nil
}

func (tm *Manager) GetTokenByKey(tokenKey string) (*tokentypes.Token, error) {
	if tokenKey == "" {
		return nil, errors.New("token key is empty")
	}
	chainID, address, ok := types.ChainAndAddressFromTokenKey(tokenKey)
	if !ok {
		return nil, errors.New("token key is invalid")
	}
	return tm.GetTokenByChainAddress(chainID, address)
}

func (tm *Manager) GetNativeTokenForChain(chainID uint64) (*tokentypes.Token, error) {
	return tm.GetTokenByChainAddress(chainID, common.Address{})
}

func (tm *Manager) GetTokensByChain(chainID uint64) ([]*tokentypes.Token, error) {
	wsdkTokens := tm.tokensManager.GetTokensByChain(chainID)
	tokens := make([]*tokentypes.Token, 0)
	for _, token := range wsdkTokens {
		tokens = append(tokens, &tokentypes.Token{Token: token})
	}

	communityTokens, err := tm.GetCustoms(true)
	if err != nil {
		return nil, err
	}
	for _, token := range communityTokens {
		if token.ChainID != chainID {
			continue
		}
		tokens = append(tokens, token)
	}

	return tokens, nil
}

func (tm *Manager) GetTokensByChains(chainIDs []uint64) ([]*tokentypes.Token, error) {
	catalogueTokens := tm.tokensManager.GetTokensByChains(chainIDs)
	tokens := make([]*tokentypes.Token, 0, len(catalogueTokens))
	for _, token := range catalogueTokens {
		tokens = append(tokens, &tokentypes.Token{Token: token})
	}

	communityTokens, err := tm.GetCustoms(true)
	if err != nil {
		return nil, err
	}
	for _, token := range communityTokens {
		if !slices.Contains(chainIDs, token.ChainID) {
			continue
		}
		tokens = append(tokens, token)
	}

	return tokens, nil
}

// GetChainTokens is GetTokensByChains narrowed to what balance fetching reads.
// It appends to dst[:0].
func (tm *Manager) GetChainTokens(chainIDs []uint64, dst []tokentypes.ChainToken) ([]tokentypes.ChainToken, error) {
	tokens := tm.tokensManager.GetChainTokens(chainIDs, dst)

	communityTokens, err := tm.GetCustoms(true)
	if err != nil {
		return nil, err
	}
	for _, token := range communityTokens {
		if !slices.Contains(chainIDs, token.ChainID) {
			continue
		}
		tokens = append(tokens, token.ChainToken())
	}

	return tokens, nil
}

func (tm *Manager) GetTokensForActiveNetworksMode() ([]*tokentypes.Token, error) {
	if tm.networkManager == nil {
		return nil, fmt.Errorf("network manager is nil")
	}
	enabledNetworks, err := tm.networkManager.GetActiveNetworks()
	if err != nil {
		return nil, err
	}

	chainIDs := make([]uint64, 0)
	for _, network := range enabledNetworks {
		chainIDs = append(chainIDs, network.ChainID)
	}

	return tm.GetTokensByChains(chainIDs)
}

// GetTokenBySymbolOnChain returns the first token of GetTokensByChain(chainID)
// whose symbol or name equals symbol ignoring ASCII case, or nil. Legacy payment
// requests name their token this way.
func (tm *Manager) GetTokenBySymbolOnChain(chainID uint64, symbol string) (*tokentypes.Token, error) {
	var candidates []*tokentypes.Token
	if symbol == "" {
		// The catalogue query rejects an empty symbol, yet some tokens lack one.
		tokens, err := tm.GetTokensByChain(chainID)
		if err != nil {
			return nil, err
		}
		candidates = tokens
	} else {
		if token, ok := tm.tokensManager.GetTokenBySymbolOnChain(chainID, symbol); ok {
			return &tokentypes.Token{Token: token}, nil
		}
		communityTokens, err := tm.GetCustoms(true)
		if err != nil {
			return nil, err
		}
		candidates = communityTokens
	}

	for _, token := range candidates {
		if token.ChainID == chainID && (equalFoldASCII(token.Symbol, symbol) || equalFoldASCII(token.Name, symbol)) {
			return token, nil
		}
	}

	return nil, nil
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

// addTokensSharingCrossChainIDsToUsedTokenKeys adds all tokens that share the same cross chain id to the used tokens keys.
func (tm *Manager) addTokensSharingCrossChainIDsToUsedTokenKeys(usedTokensKeys map[string]interface{}, testnetMode bool) error {
	tokens, err := tm.GetTokensByKeys(maps.Keys(usedTokensKeys))
	if err != nil {
		return err
	}

	crossChainIDs := make([]string, 0)
	for _, token := range tokens {
		if token.CrossChainID == "" {
			continue
		}
		crossChainIDs = append(crossChainIDs, token.CrossChainID)
	}

	if len(crossChainIDs) == 0 {
		return nil
	}

	for _, token := range tm.tokensManager.GetCrossChainTokens(crossChainIDs, nil) {
		if walletcommon.ChainID(token.ChainID).IsMainnet() == testnetMode {
			continue
		}
		usedTokensKeys[types.TokenKey(token.ChainID, token.Address)] = nil
	}

	return nil
}

// getTokenKeysForTokensOfInterestForActiveNetworksMode returns the token keys for the tokens of interest for the active networks mode (testnet or mainnet)
// On top of the used tokens keys, it adds all tokens that share the same cross chain id (because of grouping) and all mandatory tokens.
func (tm *Manager) getTokenKeysForTokensOfInterestForActiveNetworksMode() ([]string, error) {
	testnetMode, err := tm.settings.GetTestNetworksEnabled()
	if err != nil {
		return nil, err
	}

	usedTokensKeys, err := tm.tokenBalancesStorage.getUsedTokensKeys(testnetMode)
	if err != nil {
		return nil, err
	}

	// Because of grouping it's important to add all tokens that share the same cross chain id to the used tokens keys.
	err = tm.addTokensSharingCrossChainIDsToUsedTokenKeys(usedTokensKeys, testnetMode)
	if err != nil {
		return nil, err
	}

	// It's also important to add all mandatory tokens to the used tokens keys
	for _, tokenKey := range walletcommon.MandatoryTokens() {
		if _, ok := usedTokensKeys[tokenKey]; ok {
			continue
		}
		chainID, _, ok := types.ChainAndAddressFromTokenKey(tokenKey)
		if !ok {
			continue
		}
		if walletcommon.ChainID(chainID).IsMainnet() == testnetMode {
			continue
		}
		usedTokensKeys[tokenKey] = nil
	}

	return maps.Keys(usedTokensKeys), nil
}

func (tm *Manager) GetTokensOfInterestForActiveNetworksMode() ([]*tokentypes.Token, error) {
	tokensKeys, err := tm.getTokenKeysForTokensOfInterestForActiveNetworksMode()
	if err != nil {
		return nil, err
	}
	return tm.GetTokensByKeys(tokensKeys)
}

// GetTokensForFetchingMarketData returns all unique tokens for fetching market data from Coingecko.
// Special handling for test tokens, for fetching market data from Coingecko, cause their API doesn't support test tokens
// Corresponding mainnet tokens are needed to fetch market data for test tokens.
// Returns list of test tokens and list of mainnet tokens that have a cross chain id set.
func (tm *Manager) GetTokensForFetchingMarketData() ([]*tokentypes.Token, error) {
	testnetMode, err := tm.settings.GetTestNetworksEnabled()
	if err != nil {
		return nil, err
	}

	// If not in testnet mode, use the regular tokens
	if !testnetMode {
		return tm.GetTokensOfInterestForActiveNetworksMode()
	}

	// Test tokens handling...
	// Use all test tokens and add to the list only mainnet tokens that have a cross chain id set
	tokensKeys, err := tm.getTokenKeysForTokensOfInterestForActiveNetworksMode()
	if err != nil {
		return nil, err
	}
	return tm.GetTokensByKeysForFetchingMarketData(tokensKeys)
}

// GetTokensByKeysForFetchingMarketData returns all unique tokens for fetching market data from Coingecko.
// Special handling for test tokens, for fetching market data from Coingecko, cause their API doesn't support test tokens
// Corresponding mainnet tokens are needed to fetch market data for test tokens.
// Returns list of test tokens that match the given token keys and corresponding mainnet tokens for those test tokens that have a cross chain id set.
func (tm *Manager) GetTokensByKeysForFetchingMarketData(tokenKeys []string) ([]*tokentypes.Token, error) {
	testnetMode, err := tm.settings.GetTestNetworksEnabled()
	if err != nil {
		return nil, err
	}

	// If not in testnet mode, use the regular tokens
	if !testnetMode {
		return tm.GetTokensByKeys(tokenKeys)
	}

	// Test tokens handling...
	// Use corresponding mainnet tokens for the test tokens that contains the same cross chain id.
	// Only catalogue tokens whose key is requested verbatim count, once each.
	catalogueTokens, err := tm.tokensManager.GetTokensByKeys(tokenKeys)
	if err != nil {
		return nil, err
	}
	requested := make(map[string]bool, len(tokenKeys))
	for _, key := range tokenKeys {
		requested[key] = true
	}
	tokens := make([]*tokentypes.Token, 0, len(catalogueTokens))
	crossChainIDs := make([]string, 0, len(catalogueTokens))
	for _, token := range catalogueTokens {
		key := token.Key()
		if !requested[key] {
			continue
		}
		delete(requested, key)
		tokens = append(tokens, &tokentypes.Token{Token: token})
		crossChainID := token.CrossChainID
		if crossChainID == "" {
			continue
		}
		// Special handling for status test token STT, cause even it's the same token belongs to different group and has different symbol SNT/STT.
		if crossChainID == walletcommon.StatusTestTokenCrossChainID {
			crossChainID = walletcommon.StatusMainnetTokenCrossChainID
		}
		crossChainIDs = append(crossChainIDs, crossChainID)
	}

	mainnetTokenKeys := make([]string, 0) // keeps token keys of mainnet tokens that have the same cross chain id as the test tokens
	for _, token := range tm.tokensManager.GetCrossChainTokens(crossChainIDs, nil) {
		if walletcommon.ChainID(token.ChainID).IsMainnet() {
			mainnetTokenKeys = append(mainnetTokenKeys, types.TokenKey(token.ChainID, token.Address))
		}
	}

	mainnetTokens, err := tm.GetTokensByKeys(mainnetTokenKeys)
	if err != nil {
		return nil, err
	}
	tokens = append(tokens, mainnetTokens...)

	return tokens, nil
}

func (tm *Manager) GetAllTokens() ([]*tokentypes.Token, error) {
	wsdkTokens := tm.tokensManager.UniqueTokens()
	tokens := make([]*tokentypes.Token, 0)
	for _, token := range wsdkTokens {
		tokens = append(tokens, &tokentypes.Token{Token: token})
	}

	communityTokens, err := tm.GetCustoms(true)
	if err != nil {
		return nil, err
	}
	tokens = append(tokens, communityTokens...)
	return tokens, nil
}

func (tm *Manager) GetTokenList(id string) (*tokentypes.TokenList, error) {
	if id == walletcommon.CommunityTokenListID {
		communityTokens, err := tm.GetCustoms(true)
		if err != nil {
			return nil, err
		}
		return &tokentypes.TokenList{
			TokenList: &types.TokenList{
				ID:     walletcommon.CommunityTokenListID,
				Name:   communityTokenListName,
				Source: communityTokenListSource,
			},
			Tokens: communityTokens,
		}, nil
	}

	wsdkTokenList, ok := tm.tokensManager.TokenList(id)
	if ok {
		tokenList := &tokentypes.TokenList{TokenList: wsdkTokenList}
		tokenList.Tokens = make([]*tokentypes.Token, 0)
		for _, token := range wsdkTokenList.Tokens {
			tokenList.Tokens = append(tokenList.Tokens, &tokentypes.Token{Token: token})
		}
		return tokenList, nil
	}

	return nil, fmt.Errorf("token list %s not found", id)
}

func (tm *Manager) GetAllTokenLists() ([]*tokentypes.TokenList, error) {
	wsdkTokenLists := tm.tokensManager.TokenLists()
	tokenLists := make([]*tokentypes.TokenList, 0)
	for _, wsdkTokenList := range wsdkTokenLists {
		tokenList := &tokentypes.TokenList{TokenList: wsdkTokenList}
		tokenList.Tokens = make([]*tokentypes.Token, 0)
		for _, token := range wsdkTokenList.Tokens {
			tokenList.Tokens = append(tokenList.Tokens, &tokentypes.Token{Token: token})
		}
		tokenLists = append(tokenLists, tokenList)
	}

	communityTokens, err := tm.GetCustoms(true)
	if err != nil {
		return nil, err
	}

	tokenList := &tokentypes.TokenList{TokenList: &types.TokenList{
		ID:     walletcommon.CommunityTokenListID,
		Name:   communityTokenListName,
		Source: communityTokenListSource,
	}}

	tokenList.Tokens = make([]*tokentypes.Token, 0)
	tokenList.Tokens = append(tokenList.Tokens, communityTokens...)

	tokenLists = append(tokenLists, tokenList)

	return tokenLists, nil
}

func (tm *Manager) GetCachedBalances() (map[common.Address][]tokentypes.StorageToken, error) {
	return tm.tokenBalancesStorage.getBalances()
}

func (tm *Manager) CacheBalances(balances map[common.Address][]tokentypes.StorageToken) error {
	return tm.tokenBalancesStorage.saveBalances(balances)
}

func (tm *Manager) FindOrCreateTokenByAddress(ctx context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
	token, err := tm.GetTokenByChainAddress(chainID, address)
	if err == nil && token != nil {
		if token.CommunityData == nil && !token.CustomToken {
			return token, nil
		}

		tm.discoverTokenCommunityID(ctx, token, address)
		return token, nil
	}

	claim, found, err := tm.communityClaim(ctx, chainID, address)
	if err != nil {
		return nil, err
	}
	if found && claim.communityID != "" {
		// The community it names is not verified, or the claim is false. It is
		// not stored: it is no token of that community until verified.
		token, err = tm.storedToken(ctx, chainID, address)
		if token != nil || err != nil {
			return token, err
		}
		return tm.readContractMetadata(ctx, chainID, address)
	}

	// Not found among known tokens, discover it and insert it into the `tokens` table
	token, err = tm.DiscoverToken(ctx, chainID, address)
	if err != nil {
		return nil, err
	}

	communityID, read := tm.readContractCommunity(ctx, chainID, address)
	if communityID != "" {
		// It is no token of that community until verified.
		tm.saveContractCommunity(ctx, chainID, address, communityID)
		return token, nil
	}
	err = tm.UpsertCustom(*token)
	if err != nil {
		return nil, err
	}
	if read {
		tm.saveContractCommunity(ctx, chainID, address, "")
	}
	return token, nil
}

func (tm *Manager) MarkAsPreviouslyOwnedToken(token *tokentypes.Token, owner common.Address) (bool, error) {
	logutils.ZapLogger().Info("Marking token as previously owned",
		zap.Any("token", token),
		zap.Stringer("owner", owner),
	)
	if token == nil {
		return false, errors.New("token is nil")
	}
	if (owner == common.Address{}) {
		return false, errors.New("owner is nil")
	}

	tokenBalances, err := tm.tokenBalancesStorage.getBalances()
	if err != nil {
		return false, err
	}

	if tokenBalances[owner] == nil {
		tokenBalances[owner] = make([]tokentypes.StorageToken, 0)
	} else {
		for _, t := range tokenBalances[owner] {
			if t.TokenAddress == token.Token.Address && t.TokenChainID == token.Token.ChainID {
				logutils.ZapLogger().Info("Token already marked as previously owned",
					zap.Any("token", token),
					zap.Stringer("owner", owner),
				)
				return false, nil
			}
		}
	}

	// append token to the list of tokens
	tokenBalances[owner] = append(tokenBalances[owner], tokentypes.StorageToken{
		TokenAddress: token.Token.Address,
		TokenChainID: token.Token.ChainID,
		RawBalance:   "0",
		Balance:      &big.Float{},
	})

	// save the updated list of tokens
	err = tm.tokenBalancesStorage.saveBalances(tokenBalances)
	if err != nil {
		return false, err
	}

	return true, nil
}

func (tm *Manager) FindSNT(chainID uint64) (*tokentypes.Token, error) {
	address, err := snt.ContractAddress(chainID)
	if err != nil {
		return nil, err
	}

	token, err := tm.GetTokenByChainAddress(chainID, address)
	if err != nil {
		return nil, err
	}

	return token, nil
}

func (tm *Manager) DiscoverToken(ctx context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
	return tm.discoverToken(ctx, chainID, address, true)
}

func (tm *Manager) discoverToken(ctx context.Context, chainID uint64, address common.Address, needsDecimals bool) (*tokentypes.Token, error) {
	caller, err := tm.ContractMaker.NewERC20(chainID, address)
	if err != nil {
		return nil, err
	}

	name, err := caller.Name(&bind.CallOpts{
		Context: ctx,
	})
	if err != nil {
		return nil, err
	}

	symbol, err := caller.Symbol(&bind.CallOpts{
		Context: ctx,
	})
	if err != nil {
		return nil, err
	}

	decimal, err := caller.Decimals(&bind.CallOpts{
		Context: ctx,
	})
	if err != nil && (needsDecimals || !isUnusableAnswer(err)) {
		return nil, err
	}

	return &tokentypes.Token{
		Token: &types.Token{
			Address:  address,
			Name:     name,
			Symbol:   symbol,
			Decimals: uint(decimal),
			ChainID:  chainID,
		},
	}, nil
}

// readCommunityTokenMetadata is DiscoverToken for community tokens, which can be
// ERC721: those have no decimals.
func (tm *Manager) readCommunityTokenMetadata(ctx context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
	return tm.discoverToken(ctx, chainID, address, false)
}

func (tm *Manager) GetPreviouslyOwnedTokens() (map[common.Address][]*tokentypes.Token, error) {
	balancesPerAccount, err := tm.tokenBalancesStorage.getBalances()
	if err != nil {
		return nil, err
	}

	// Map iteration order is not stable; remember each lookup's account.
	var ids []types.ChainAddress
	var owners []common.Address
	for account, balances := range balancesPerAccount {
		for _, balance := range balances {
			ids = append(ids, types.ChainAddress{ChainID: balance.TokenChainID, Address: balance.TokenAddress})
			owners = append(owners, account)
		}
	}
	found, err := tm.GetTokensByChainAddresses(ids)
	if err != nil {
		return nil, err
	}
	tokens := make(map[common.Address][]*tokentypes.Token)
	for i, token := range found {
		if token == nil {
			return nil, fmt.Errorf("custom token not found: chainID %d, address %s", ids[i].ChainID, ids[i].Address)
		}
		tokens[owners[i]] = append(tokens[owners[i]], token)
	}

	return tokens, nil
}

func (tm *Manager) onAccountsRemoved(removedAddresses []common.Address) {
	for _, account := range removedAddresses {
		err := tm.tokenBalancesStorage.removeTokenBalances(account)
		if err != nil {
			logutils.ZapLogger().Error("token.Manager: can't remove token balances", zap.Error(err))
		}
	}
}
func (tm *Manager) GetCachedBalancesByChain(accounts []common.Address, tokens []*tokentypes.Token) (map[uint64]map[common.Address]map[common.Address]*hexutil.Big, error) {
	return tm.tokenBalancesStorage.getCachedBalancesByChain(accounts, tokens)
}
