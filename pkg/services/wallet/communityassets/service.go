// Package communityassets finds the community tokens among the ERC20 and ERC721 tokens the
// accounts ever received, and verifies them against the communities they name.
package communityassets

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"
	"go.uber.org/zap"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/healthmanager/provider_errors"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/wallet/activityfetcher"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty/activity/alchemy"
	"github.com/status-im/status-go/pkg/services/wallet/token"
	types "github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

const (
	defaultStartDelay = 5 * time.Second
	defaultEventDelay = 2 * time.Second
	minRetryDelay     = 5 * time.Minute
	maxRetryDelay     = time.Hour
	maxLookupDelay    = 6 * time.Hour
	// recheckInterval is how long false and unknown claims stand before the
	// community is looked up again.
	recheckInterval = 24 * time.Hour
	historyPageGap  = 2 * time.Second
	// maxFetchesPerRun limits the communities asked for from store nodes at once.
	maxFetchesPerRun = 10
	// claimsPerSave limits what is read again after a stop.
	claimsPerSave = 20
)

type Tokens interface {
	UnclaimedContracts(ctx context.Context, contracts []types.ChainAddress) ([]types.ChainAddress, error)
	UnconfirmedContracts(ctx context.Context) ([]token.UnconfirmedContract, error)
	SaveUnreadContracts(ctx context.Context, chainID uint64, contracts map[common.Address]bool) error
	SaveCommunityClaims(ctx context.Context, chainID uint64, communityIDs map[common.Address]string) error
	CommunitiesToVerify(ctx context.Context, recheckBefore time.Time) ([]token.CommunityClaims, error)
	SettleListedClaims(ctx context.Context, claims token.CommunityClaims, listed []tokentypes.CommunityAsset) error
	SettleUnknownClaims(ctx context.Context, claims token.CommunityClaims) error
}

// CommunityLookup finds the tokens a community lists in its description.
type CommunityLookup interface {
	// StoredCommunityAssets reads the stored description.
	StoredCommunityAssets(communityID string) (listed []tokentypes.CommunityAsset, found bool, err error)
	// FetchCommunityAssets asks store nodes for the latest description. It
	// returns an error, and not found as false, unless the lookup was completed.
	FetchCommunityAssets(communityID string) (listed []tokentypes.CommunityAsset, found bool, err error)
}

// ClaimReader reads the community that a contract names, empty when it names none.
type ClaimReader interface {
	CommunityOf(ctx context.Context, chainID uint64, contract common.Address) (string, error)
}

type StoredTransfers interface {
	StoredTokenContracts(ctx context.Context) (map[uint64][]common.Address, error)
	StoredTransferCount(ctx context.Context, chainID uint64, address common.Address) (int, error)
}

type TransferHistory interface {
	FetchReceivedTokens(ctx context.Context, chainID uint64, account common.Address, toBlock uint64) (*alchemy.ReceivedTokensPage, error)
}

type Networks interface {
	GetActiveNetworks() ([]*params.Network, error)
}

type Accounts interface {
	GetWalletAddresses() ([]cryptotypes.Address, error)
}

type Config struct {
	Tokens          Tokens
	Claims          ClaimReader
	StoredTransfers StoredTransfers
	History         TransferHistory
	Scans           *ScanStore
	Networks        Networks
	Accounts        Accounts
	Feed            *event.Feed
}

type Service struct {
	Config
	logger     *zap.Logger
	startDelay time.Duration
	eventDelay time.Duration
	pageGap    time.Duration
	afterRun   func() // for tests

	lookupMu sync.Mutex
	lookup   CommunityLookup

	// reopened holds the histories to search again from the latest transfer.
	reopenedMu sync.Mutex
	reopened   map[history]struct{}

	// runMu keeps the run of a stopped Start apart from the one after it.
	runMu sync.Mutex
	// retries holds when a community whose lookup failed is looked up again.
	retries map[string]retry
}

type history struct {
	chainID uint64
	account common.Address
}

type retry struct {
	at    time.Time
	delay time.Duration
}

func NewService(config Config) *Service {
	return &Service{
		Config:     config,
		logger:     logutils.ZapLogger().Named("CommunityAssets"),
		startDelay: defaultStartDelay,
		eventDelay: defaultEventDelay,
		pageGap:    historyPageGap,
		retries:    make(map[string]retry),
		reopened:   make(map[history]struct{}),
	}
}

// SetCommunityLookup sets the lookup, which exists only once the messenger does.
func (s *Service) SetCommunityLookup(lookup CommunityLookup) {
	s.lookupMu.Lock()
	defer s.lookupMu.Unlock()
	s.lookup = lookup
}

// Start looks for community tokens until ctx is done.
func (s *Service) Start(ctx context.Context) {
	trigger := make(chan struct{}, 1)
	events := make(chan walletevent.Event, 10)
	sub := s.Feed.Subscribe(events)

	go func() {
		defer panics.LogOnPanic()
		defer sub.Unsubscribe()
		for {
			select {
			case <-ctx.Done():
				return
			case <-sub.Err():
				return
			case ev := <-events:
				if ev.Type == activityfetcher.EventActivityTransfersSkipped {
					s.reopenHistory(ev.ChainID, ev.Accounts)
				}
				switch ev.Type {
				case activityfetcher.EventActivityTransfersSkipped,
					walletevent.EventCommunityAssetClaimed,
					activityfetcher.EventActivityFetchComplete,
					activityfetcher.EventActivityNewTransfersDetected:
					select {
					case trigger <- struct{}{}:
					default:
					}
				}
			}
		}
	}()

	go func() {
		defer panics.LogOnPanic()
		s.loop(ctx, trigger)
	}()
}

func (s *Service) loop(ctx context.Context, trigger <-chan struct{}) {
	timer := time.NewTimer(s.startDelay)
	defer timer.Stop()
	retryDelay := minRetryDelay
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
			timer.Reset(s.eventDelay)
			continue
		case <-timer.C:
		}

		next, err := s.run(ctx)
		if ctx.Err() != nil {
			return
		}
		delay := max(time.Until(next), minRetryDelay)
		if err == nil {
			retryDelay = minRetryDelay
		} else {
			s.logger.Debug("community tokens are left to check", zap.Error(err))
			delay = min(delay, retryDelay)
			retryDelay = min(2*retryDelay, maxRetryDelay)
		}
		timer.Reset(delay)
		if s.afterRun != nil {
			s.afterRun()
		}
	}
}

// run looks once at all that is not settled. It returns when to look again, and
// an error when it could not look at all of it.
func (s *Service) run(ctx context.Context) (next time.Time, err error) {
	s.runMu.Lock()
	defer s.runMu.Unlock()

	next = time.Now().Add(recheckInterval)
	networks, err := s.Networks.GetActiveNetworks()
	if err != nil {
		return next, err
	}
	chainIDs := make([]uint64, 0, len(networks))
	for _, network := range networks {
		chainIDs = append(chainIDs, network.ChainID)
	}

	claimsErr := s.readKnownContracts(ctx, chainIDs)
	lookupsLeft, verifyErr := s.verifyClaims(ctx)
	searched, historyErr := s.searchHistory(ctx, chainIDs)
	if searched {
		lookupsLeft, verifyErr = s.verifyClaims(ctx)
	}
	if lookupsLeft {
		next = time.Now().Add(minRetryDelay)
	}
	for _, retry := range s.retries {
		next = earliestAfterNow(next, retry.at)
	}
	unconfirmed, err := s.Tokens.UnconfirmedContracts(ctx)
	for _, contract := range unconfirmed {
		if slices.Contains(chainIDs, contract.ChainID) {
			next = earliestAfterNow(next, contract.ReadAfter)
		}
	}
	return next, errors.Join(claimsErr, verifyErr, historyErr, err)
}

func earliestAfterNow(next, other time.Time) time.Time {
	if other.After(time.Now()) && other.Before(next) {
		return other
	}
	return next
}

func (s *Service) reopenHistory(chainID uint64, accounts []common.Address) {
	s.reopenedMu.Lock()
	defer s.reopenedMu.Unlock()
	for _, account := range accounts {
		s.reopened[history{chainID, account}] = struct{}{}
	}
}

func (s *Service) resetReopened(ctx context.Context) error {
	s.reopenedMu.Lock()
	defer s.reopenedMu.Unlock()
	for reopened := range s.reopened {
		if err := s.Scans.set(ctx, reopened.chainID, reopened.account, scan{}); err != nil {
			return err
		}
		delete(s.reopened, reopened)
	}
	return nil
}

// readKnownContracts reads the claims of the stored transfers' contracts, and
// of those known only from the description of a community.
func (s *Service) readKnownContracts(ctx context.Context, chainIDs []uint64) error {
	received, err := s.StoredTransfers.StoredTokenContracts(ctx)
	if err != nil {
		return err
	}
	unconfirmed, err := s.Tokens.UnconfirmedContracts(ctx)
	if err != nil {
		return err
	}

	var errs []error
	for _, chainID := range chainIDs {
		unclaimed, err := s.unclaimed(ctx, chainID, received[chainID])
		if err != nil {
			return err
		}
		for _, contract := range unconfirmed {
			if contract.ChainID == chainID && !contract.ReadAfter.After(time.Now()) {
				unclaimed = append(unclaimed, contract.Address)
			}
		}
		unreached, err := s.readClaims(ctx, chainID, unclaimed)
		if err != nil {
			return err
		}
		errs = append(errs, unreached)
	}
	return errors.Join(errs...)
}

func (s *Service) unclaimed(ctx context.Context, chainID uint64, contracts []common.Address) ([]common.Address, error) {
	ids := make([]types.ChainAddress, 0, len(contracts))
	for _, contract := range contracts {
		ids = append(ids, types.ChainAddress{ChainID: chainID, Address: contract})
	}
	ids, err := s.Tokens.UnclaimedContracts(ctx, ids)
	if err != nil {
		return nil, err
	}
	unclaimed := make([]common.Address, 0, len(ids))
	for _, id := range ids {
		unclaimed = append(unclaimed, id.Address)
	}
	return unclaimed, nil
}

// readClaims asks the contracts which community they name, one call each: in a
// multicall, one contract can use up the gas of those after it. The ones that
// give no answer are stored to be read later; unreached tells why some could not
// even be reached.
func (s *Service) readClaims(ctx context.Context, chainID uint64, contracts []common.Address) (unreached error, err error) {
	var errs []error
	for chunk := range slices.Chunk(contracts, claimsPerSave) {
		communityIDs := make(map[common.Address]string, len(chunk))
		unread := make(map[common.Address]bool)
		for _, contract := range chunk {
			communityID, err := s.Claims.CommunityOf(ctx, chainID, contract)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil {
				communityIDs[contract] = communityID
				continue
			}
			err = fmt.Errorf("contract %s: %w", types.TokenKey(chainID, contract), err)
			_, isRPCError := provider_errors.IsRPCError(err)
			unread[contract] = isRPCError || errors.Is(err, bind.ErrNoCode)
			if !unread[contract] {
				errs = append(errs, err)
			}
		}
		if err := s.Tokens.SaveCommunityClaims(ctx, chainID, communityIDs); err != nil {
			return nil, err
		}
		if err := s.Tokens.SaveUnreadContracts(ctx, chainID, unread); err != nil {
			return nil, err
		}
	}
	return errors.Join(errs...), nil
}

func (s *Service) communityLookup() CommunityLookup {
	s.lookupMu.Lock()
	defer s.lookupMu.Unlock()
	return s.lookup
}

var errNoLookup = errors.New("communities can't be looked up yet")

// verifyClaims returns whether it left communities for the next run. The ones
// whose lookup failed are in s.retries.
func (s *Service) verifyClaims(ctx context.Context) (left bool, err error) {
	communities, err := s.Tokens.CommunitiesToVerify(ctx, time.Now().Add(-recheckInterval))
	if err != nil || len(communities) == 0 {
		return false, err
	}
	lookup := s.communityLookup()
	if lookup == nil {
		return false, errNoLookup
	}

	var errs []error
	fetches := 0
	for _, claims := range communities {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		listed, found, err := lookup.StoredCommunityAssets(claims.CommunityID)
		if err == nil && found && listsAll(listed, claims.Contracts) {
			errs = append(errs, s.Tokens.SettleListedClaims(ctx, claims, listed))
			continue
		}

		failed := s.retries[claims.CommunityID]
		if time.Now().Before(failed.at) {
			continue
		}
		if fetches == maxFetchesPerRun {
			left = true
			continue
		}
		fetches++
		err = s.verifyWithStoreNodes(ctx, lookup, claims)
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			s.logger.Debug("community lookup failed", zap.String("communityID", claims.CommunityID), zap.Error(err))
			delay := min(max(2*failed.delay, minRetryDelay), maxLookupDelay)
			s.retries[claims.CommunityID] = retry{at: time.Now().Add(delay), delay: delay}
			continue
		}
		delete(s.retries, claims.CommunityID)
	}
	return left, errors.Join(errs...)
}

func (s *Service) verifyWithStoreNodes(ctx context.Context, lookup CommunityLookup, claims token.CommunityClaims) error {
	listed, found, err := lookup.FetchCommunityAssets(claims.CommunityID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if !found {
		return s.Tokens.SettleUnknownClaims(ctx, claims)
	}
	return s.Tokens.SettleListedClaims(ctx, claims, listed)
}

func listsAll(listed []tokentypes.CommunityAsset, contracts []types.ChainAddress) bool {
	for _, contract := range contracts {
		if !slices.ContainsFunc(listed, func(asset tokentypes.CommunityAsset) bool {
			return asset.ChainID == contract.ChainID && asset.Address == contract.Address
		}) {
			return false
		}
	}
	return true
}

// searchHistory goes through the incoming transfers older than the stored ones,
// once for each account and network. It returns whether it read any page.
func (s *Service) searchHistory(ctx context.Context, chainIDs []uint64) (bool, error) {
	if err := s.resetReopened(ctx); err != nil {
		return false, err
	}
	accounts, err := s.Accounts.GetWalletAddresses()
	if err != nil {
		return false, err
	}
	searched := false
	var errs []error
	for _, account := range accounts {
		for _, chainID := range chainIDs {
			read, err := s.searchAccountHistory(ctx, chainID, common.Address(account))
			if ctx.Err() != nil {
				return searched, ctx.Err()
			}
			searched = searched || read
			errs = append(errs, err)
		}
	}
	return searched, errors.Join(errs...)
}

func (s *Service) searchAccountHistory(ctx context.Context, chainID uint64, account common.Address) (searched bool, err error) {
	progress, err := s.Scans.get(ctx, chainID, account)
	if err != nil || progress.done {
		return false, err
	}
	stored, err := s.StoredTransfers.StoredTransferCount(ctx, chainID, account)
	if err != nil || stored == 0 {
		return false, err
	}
	if stored < alchemy.MaxAssetTransfersCount {
		// The first fetch brought the whole history.
		return false, s.Scans.set(ctx, chainID, account, scan{done: true})
	}

	var errs []error
	for {
		page, err := s.History.FetchReceivedTokens(ctx, chainID, account, progress.nextBlock)
		if err != nil {
			return searched, errors.Join(append(errs, err)...)
		}
		unclaimed, err := s.unclaimed(ctx, chainID, page.Contracts)
		if err != nil {
			return searched, err
		}
		unreached, err := s.readClaims(ctx, chainID, unclaimed)
		if err != nil {
			return searched, err
		}
		errs = append(errs, unreached)
		searched = true
		progress = scan{nextBlock: page.NextBlock, done: page.Last}
		if err := s.Scans.set(ctx, chainID, account, progress); err != nil || progress.done {
			return searched, errors.Join(append(errs, err)...)
		}

		select {
		case <-ctx.Done():
			return searched, ctx.Err()
		case <-time.After(s.pageGap):
		}
	}
}
