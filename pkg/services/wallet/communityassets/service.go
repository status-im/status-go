// Package communityassets finds the community tokens among the ERC20 and ERC721 tokens the
// accounts hold, and verifies them against the communities they name.
package communityassets

import (
	"context"
	"encoding/json"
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
	"github.com/status-im/status-go/pkg/services/wallet/collectibles"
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
	maxLookupDelay    = time.Hour
	// maxUnreached is how many contracts in a row may fail before a network is left for later.
	maxUnreached = 3
	// recheckInterval is how long false and unknown claims stand before the
	// community is looked up again.
	recheckInterval = 24 * time.Hour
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

// Holdings returns the contracts of the ERC20 and ERC721 tokens an account holds,
// and those it could read when it returns an error.
type Holdings interface {
	HeldTokenContracts(ctx context.Context, chainID uint64, account common.Address) ([]common.Address, error)
}

type Networks interface {
	GetActiveNetworks() ([]*params.Network, error)
}

type Accounts interface {
	GetWalletAddresses() ([]cryptotypes.Address, error)
}

type Config struct {
	Tokens   Tokens
	Claims   ClaimReader
	Holdings Holdings
	Networks Networks
	Accounts Accounts
	Feed     *event.Feed
}

type Service struct {
	Config
	logger     *zap.Logger
	startDelay time.Duration
	eventDelay time.Duration
	afterRun   func() // for tests

	lookupMu sync.Mutex
	lookup   CommunityLookup

	// runMu keeps the run of a stopped Start apart from the one after it.
	runMu sync.Mutex
	// retries holds when a community whose lookup failed is looked up again.
	retries map[string]retry

	// The holdings of an account on a network are asked for again once it got
	// new transfers: changes counts those, read what it was when last read.
	holdingsMu sync.Mutex
	changes    map[holding]int
	read       map[holding]int
}

type holding struct {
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
		retries:    make(map[string]retry),
		changes:    make(map[holding]int),
		read:       make(map[holding]int),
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
				if !s.handleEvent(ev) {
					continue
				}
				select {
				case trigger <- struct{}{}:
				default:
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

	// Contracts left unread now are stored and read in a later run.
	claimsErr := s.readUnconfirmedContracts(ctx, chainIDs)
	holdingsErr := s.readHeldContracts(ctx, chainIDs)
	lookupsLeft, verifyErr := s.verifyClaims(ctx)
	if ctx.Err() != nil {
		return next, ctx.Err()
	}
	if lookupsLeft {
		next = time.Now().Add(minRetryDelay)
	}
	for _, retry := range s.retries {
		next = earliestAfterNow(next, retry.at)
	}
	unconfirmed, err := s.Tokens.UnconfirmedContracts(ctx)
	err = errors.Join(holdingsErr, claimsErr, verifyErr, err)
	for _, contract := range unconfirmed {
		if slices.Contains(chainIDs, contract.ChainID) {
			readAfter := contract.ReadAfter
			if soon := time.Now().Add(minRetryDelay); err == nil && readAfter.Before(soon) {
				// It fell due during this run. After an error, the run is retried anyway.
				readAfter = soon
			}
			next = earliestAfterNow(next, readAfter)
		}
	}
	return next, err
}

func earliestAfterNow(next, other time.Time) time.Time {
	if other.After(time.Now()) && other.Before(next) {
		return other
	}
	return next
}

// handleEvent returns whether the event calls for a run.
func (s *Service) handleEvent(ev walletevent.Event) bool {
	switch ev.Type {
	case walletevent.EventCommunityAssetClaimed:
		return true
	case activityfetcher.EventActivityNewTransfersDetected:
		s.holdingsChanged(ev.ChainID, ev.Accounts)
		return true
	case collectibles.EventCollectiblesOwnershipUpdatePartial, collectibles.EventCollectiblesOwnershipUpdateFinished:
		var update collectibles.OwnershipUpdateMessage
		if json.Unmarshal([]byte(ev.Message), &update) != nil || len(update.Added) == 0 {
			return false
		}
		s.holdingsChanged(ev.ChainID, ev.Accounts)
		return true
	}
	return false
}

func (s *Service) holdingsChanged(chainID uint64, accounts []common.Address) {
	s.holdingsMu.Lock()
	defer s.holdingsMu.Unlock()
	for _, account := range accounts {
		s.changes[holding{chainID, account}]++
	}
}

// holdingsToRead returns whether the holdings are to be read, and the changes
// to give holdingsRead once they are.
func (s *Service) holdingsToRead(h holding) (int, bool) {
	s.holdingsMu.Lock()
	defer s.holdingsMu.Unlock()
	read, ok := s.read[h]
	return s.changes[h], !ok || read != s.changes[h]
}

func (s *Service) holdingsRead(h holding, changes int) {
	s.holdingsMu.Lock()
	defer s.holdingsMu.Unlock()
	s.read[h] = changes
}

// readHeldContracts reads the claims of the contracts of the tokens the accounts
// hold, once at start and again after new transfers.
func (s *Service) readHeldContracts(ctx context.Context, chainIDs []uint64) error {
	accounts, err := s.Accounts.GetWalletAddresses()
	if err != nil {
		return err
	}
	var errs []error
	for _, account := range accounts {
		for _, chainID := range chainIDs {
			h := holding{chainID, common.Address(account)}
			changes, due := s.holdingsToRead(h)
			if !due {
				continue
			}
			held, heldErr := s.Holdings.HeldTokenContracts(ctx, chainID, h.account)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, heldErr)
			unclaimed, err := s.unclaimed(ctx, chainID, held)
			if err != nil {
				return err
			}
			unreached, err := s.readClaims(ctx, chainID, unclaimed)
			if err != nil {
				return err
			}
			errs = append(errs, unreached)
			if heldErr == nil {
				s.holdingsRead(h, changes)
			}
		}
	}
	return errors.Join(errs...)
}

// readUnconfirmedContracts reads the claims of the contracts known only from the
// description of a community, and of those that could not be read before.
func (s *Service) readUnconfirmedContracts(ctx context.Context, chainIDs []uint64) error {
	unconfirmed, err := s.Tokens.UnconfirmedContracts(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, chainID := range chainIDs {
		var due []common.Address
		for _, contract := range unconfirmed {
			if contract.ChainID == chainID && !contract.ReadAfter.After(time.Now()) {
				due = append(due, contract.Address)
			}
		}
		unreached, err := s.readClaims(ctx, chainID, due)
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
	failed := 0
	for chunk := range slices.Chunk(contracts, claimsPerSave) {
		communityIDs := make(map[common.Address]string, len(chunk))
		unread := make(map[common.Address]bool)
		for _, contract := range chunk {
			if failed == maxUnreached {
				unread[contract] = false
				continue
			}
			communityID, err := s.Claims.CommunityOf(ctx, chainID, contract)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil {
				communityIDs[contract] = communityID
				failed = 0
				continue
			}
			err = fmt.Errorf("contract %s: %w", types.TokenKey(chainID, contract), err)
			_, isRPCError := provider_errors.IsRPCError(err)
			unread[contract] = isRPCError || errors.Is(err, bind.ErrNoCode)
			if unread[contract] {
				failed = 0
			} else {
				failed++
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
	var unavailable error
	fetches := 0
	for _, claims := range communities {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		listed, found, err := lookup.StoredCommunityAssets(claims.CommunityID)
		if err == nil && found {
			var unlisted []types.ChainAddress
			claims, unlisted = splitListed(claims, listed)
			if len(claims.Contracts) > 0 {
				errs = append(errs, s.Tokens.SettleListedClaims(ctx, claims, listed))
			}
			claims.Contracts = unlisted
			if len(unlisted) == 0 {
				continue
			}
		}

		failed := s.retries[claims.CommunityID]
		if unavailable != nil || time.Now().Before(failed.at) {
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
		if errors.Is(err, tokentypes.ErrCommunityLookupUnavailable) {
			unavailable = err
			continue
		}
		if err != nil {
			s.logger.Debug("community lookup failed", zap.String("communityID", claims.CommunityID), zap.Error(err))
			delay := min(max(2*failed.delay, minRetryDelay), maxLookupDelay)
			s.retries[claims.CommunityID] = retry{at: time.Now().Add(delay), delay: delay}
			continue
		}
		delete(s.retries, claims.CommunityID)
	}
	return left, errors.Join(append(errs, unavailable)...)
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

// splitListed returns the claims that listed verifies, and the contracts it
// doesn't list: the description can be older than them.
func splitListed(claims token.CommunityClaims, listed []tokentypes.CommunityAsset) (token.CommunityClaims, []types.ChainAddress) {
	verified := token.CommunityClaims{CommunityID: claims.CommunityID}
	var unlisted []types.ChainAddress
	for _, contract := range claims.Contracts {
		if slices.ContainsFunc(listed, func(asset tokentypes.CommunityAsset) bool {
			return asset.ChainID == contract.ChainID && asset.Address == contract.Address
		}) {
			verified.Contracts = append(verified.Contracts, contract)
		} else {
			unlisted = append(unlisted, contract)
		}
	}
	return verified, unlisted
}
