package communityassets

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"
	"github.com/stretchr/testify/require"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/walletdb"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/wallet/activityfetcher"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty/activity/alchemy"
	"github.com/status-im/status-go/pkg/services/wallet/token"
	types "github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

const (
	chain     = uint64(10)
	community = "0x02aa"
)

var (
	errOffline = errors.New("offline")
	account    = common.Address{0x1}
	assetA     = tokentypes.CommunityAsset{ChainID: chain, Address: common.Address{0xa}, Symbol: "AAA"}
	assetB     = tokentypes.CommunityAsset{ChainID: chain, Address: common.Address{0xb}, Symbol: "BBB"}
)

// fakeTokens settles claims in memory.
type fakeTokens struct {
	claims      map[common.Address]string
	settled     map[common.Address]string
	unconfirmed []token.UnconfirmedContract
	failedReads map[common.Address]int
	communities []token.CommunityClaims // overrides claims
}

func (f *fakeTokens) UnclaimedContracts(_ context.Context, contracts []types.ChainAddress) ([]types.ChainAddress, error) {
	var result []types.ChainAddress
	for _, contract := range contracts {
		_, ok := f.claims[contract.Address]
		ok = ok || slices.ContainsFunc(f.unconfirmed, func(c token.UnconfirmedContract) bool { return c.ChainAddress == contract })
		if !ok {
			result = append(result, contract)
		}
	}
	return result, nil
}

func (f *fakeTokens) UnconfirmedContracts(context.Context) ([]token.UnconfirmedContract, error) {
	return f.unconfirmed, nil
}

func (f *fakeTokens) SaveUnreadContracts(_ context.Context, chainID uint64, contracts map[common.Address]bool) error {
	for address, reached := range contracts {
		f.unconfirmed = slices.DeleteFunc(f.unconfirmed, func(c token.UnconfirmedContract) bool { return c.Address == address })
		unread := token.UnconfirmedContract{ChainAddress: types.ChainAddress{ChainID: chainID, Address: address}}
		if reached {
			f.failedReads[address]++
			unread.ReadAfter = time.Now().Add(2 * time.Hour)
		}
		f.unconfirmed = append(f.unconfirmed, unread)
	}
	return nil
}

func (f *fakeTokens) SaveCommunityClaims(_ context.Context, _ uint64, communityIDs map[common.Address]string) error {
	for address, communityID := range communityIDs {
		f.claims[address] = communityID
		f.unconfirmed = slices.DeleteFunc(f.unconfirmed, func(c token.UnconfirmedContract) bool { return c.Address == address })
	}
	return nil
}

func (f *fakeTokens) CommunitiesToVerify(context.Context, time.Time) ([]token.CommunityClaims, error) {
	if f.communities != nil {
		return f.communities, nil
	}
	byCommunity := make(map[string][]types.ChainAddress)
	for address, communityID := range f.claims {
		if communityID != "" && f.settled[address] == "" {
			byCommunity[communityID] = append(byCommunity[communityID], types.ChainAddress{ChainID: chain, Address: address})
		}
	}
	var result []token.CommunityClaims
	for communityID, contracts := range byCommunity {
		result = append(result, token.CommunityClaims{CommunityID: communityID, Contracts: contracts})
	}
	return result, nil
}

func (f *fakeTokens) SettleListedClaims(_ context.Context, claims token.CommunityClaims, listed []tokentypes.CommunityAsset) error {
	for _, contract := range claims.Contracts {
		f.settled[contract.Address] = "false"
	}
	for _, asset := range listed {
		f.settled[asset.Address] = "verified"
	}
	return nil
}

func (f *fakeTokens) SettleUnknownClaims(_ context.Context, claims token.CommunityClaims) error {
	for _, contract := range claims.Contracts {
		f.settled[contract.Address] = "unknown"
	}
	return nil
}

type lookupResult struct {
	listed []tokentypes.CommunityAsset
	found  bool
	err    error
}

type fakeLookup struct {
	stored  lookupResult
	fetched lookupResult
	fetches int
	asked   []string
	failing map[string]bool
}

func (f *fakeLookup) StoredCommunityAssets(string) ([]tokentypes.CommunityAsset, bool, error) {
	return f.stored.listed, f.stored.found, f.stored.err
}

func (f *fakeLookup) FetchCommunityAssets(communityID string) ([]tokentypes.CommunityAsset, bool, error) {
	f.fetches++
	f.asked = append(f.asked, communityID)
	if f.failing[communityID] {
		return nil, false, errOffline
	}
	return f.fetched.listed, f.fetched.found, f.fetched.err
}

type fakeClaims struct {
	communities map[common.Address]string
	failing     map[common.Address]bool
	unreadable  map[common.Address]bool // reached, without a usable answer
	reads       int
	onRead      func()
}

func (f *fakeClaims) CommunityOf(_ context.Context, _ uint64, contract common.Address) (string, error) {
	f.reads++
	if f.onRead != nil {
		f.onRead()
	}
	if f.failing[contract] {
		return "", errOffline
	}
	if f.unreadable[contract] {
		return "", bind.ErrNoCode
	}
	return f.communities[contract], nil
}

type fakeTransfers struct {
	contracts map[uint64][]common.Address
	count     int
}

func (f *fakeTransfers) StoredTokenContracts(context.Context) (map[uint64][]common.Address, error) {
	return f.contracts, nil
}

func (f *fakeTransfers) StoredTransferCount(context.Context, uint64, common.Address) (int, error) {
	return f.count, nil
}

// fakeHistory serves one page per block asked for.
type fakeHistory struct {
	pages map[uint64]*alchemy.ReceivedTokensPage
	asked []uint64
}

func (f *fakeHistory) FetchReceivedTokens(_ context.Context, _ uint64, _ common.Address, toBlock uint64) (*alchemy.ReceivedTokensPage, error) {
	f.asked = append(f.asked, toBlock)
	page := f.pages[toBlock]
	if page == nil {
		return nil, errOffline
	}
	return page, nil
}

type fakeNetworks struct{}

func (fakeNetworks) GetActiveNetworks() ([]*params.Network, error) {
	return []*params.Network{{ChainID: chain}}, nil
}

type fakeAccounts struct{}

func (fakeAccounts) GetWalletAddresses() ([]cryptotypes.Address, error) {
	return []cryptotypes.Address{cryptotypes.Address(account)}, nil
}

type env struct {
	*Service
	next      time.Time
	tokens    *fakeTokens
	lookup    *fakeLookup
	claims    *fakeClaims
	transfers *fakeTransfers
	history   *fakeHistory
}

func (e *env) run(ctx context.Context) error {
	next, err := e.Service.run(ctx)
	e.next = next
	return err
}

func (e *env) requireNextIn(t *testing.T, delay time.Duration) {
	t.Helper()
	require.InDelta(t, delay.Minutes(), time.Until(e.next).Minutes(), 1)
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db, err := testutils.SetupTestMemorySQLDB(walletdb.DbInitializer{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	e := &env{
		tokens:    &fakeTokens{claims: make(map[common.Address]string), settled: make(map[common.Address]string), failedReads: make(map[common.Address]int)},
		lookup:    &fakeLookup{},
		claims:    &fakeClaims{communities: map[common.Address]string{assetA.Address: community, assetB.Address: community}, failing: make(map[common.Address]bool), unreadable: make(map[common.Address]bool)},
		transfers: &fakeTransfers{contracts: map[uint64][]common.Address{chain: {assetA.Address}}, count: 1},
		history:   &fakeHistory{},
	}
	e.Service = NewService(Config{
		Tokens: e.tokens, Claims: e.claims, StoredTransfers: e.transfers, History: e.history,
		Scans: NewScanStore(db), Networks: fakeNetworks{}, Accounts: fakeAccounts{}, Feed: &event.Feed{},
	})
	e.pageGap = 0
	e.SetCommunityLookup(e.lookup)
	return e
}

func TestReceivedTokenIsVerifiedByStoredDescription(t *testing.T) {
	e := newEnv(t)
	e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA}, found: true}

	require.NoError(t, e.run(context.Background()))
	require.Equal(t, "verified", e.tokens.settled[assetA.Address])
	require.Zero(t, e.lookup.fetches)

	// Settled contracts are not read again.
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, 1, e.claims.reads)
}

func TestReceivedTokenOfNeverSeenCommunity(t *testing.T) {
	for name, tc := range map[string]struct {
		stored  lookupResult
		fetched lookupResult
		want    string
	}{
		"fetched, lists it":                   {fetched: lookupResult{listed: []tokentypes.CommunityAsset{assetA}, found: true}, want: "verified"},
		"fetched, does not list it":           {fetched: lookupResult{listed: []tokentypes.CommunityAsset{assetB}, found: true}, want: "false"},
		"not found":                           {want: "unknown"},
		"lookup failed":                       {fetched: lookupResult{err: errOffline}, want: ""},
		"stored is stale, fetched lists it":   {stored: lookupResult{found: true}, fetched: lookupResult{listed: []tokentypes.CommunityAsset{assetA}, found: true}, want: "verified"},
		"stored is stale, lookup failed":      {stored: lookupResult{found: true}, fetched: lookupResult{err: errOffline}, want: ""},
		"stored can't be read, found at last": {stored: lookupResult{err: errOffline}, fetched: lookupResult{listed: []tokentypes.CommunityAsset{assetA}, found: true}, want: "verified"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.lookup.stored, e.lookup.fetched = tc.stored, tc.fetched
			require.NoError(t, e.run(context.Background()))
			if tc.want == "" {
				e.requireNextIn(t, minRetryDelay)
			} else {
				e.requireNextIn(t, recheckInterval)
			}
			require.Equal(t, tc.want, e.tokens.settled[assetA.Address])
			require.Equal(t, 1, e.lookup.fetches)
		})
	}
}

func TestFailedLookupIsRepeatedLessAndLess(t *testing.T) {
	e := newEnv(t)
	e.lookup.fetched.err = errOffline
	delay := minRetryDelay
	for i := 1; i <= 10; i++ {
		require.NoError(t, e.run(context.Background()))
		require.NoError(t, e.run(context.Background()))
		require.Equal(t, i, e.lookup.fetches)
		e.requireNextIn(t, delay)
		delay = min(2*delay, maxLookupDelay)
		e.retries[community] = retry{at: time.Now().Add(-time.Second), delay: e.retries[community].delay}
	}

	e.lookup.fetched = lookupResult{}
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, "unknown", e.tokens.settled[assetA.Address])
	require.Empty(t, e.retries)
}

func TestFailingLookupsDoNotHoldBackOthers(t *testing.T) {
	e := newEnv(t)
	e.lookup.failing = make(map[string]bool)
	for i := 0; i < maxFetchesPerRun; i++ {
		id := fmt.Sprintf("failing-%d", i)
		e.lookup.failing[id] = true
		e.tokens.communities = append(e.tokens.communities, token.CommunityClaims{CommunityID: id})
	}
	e.tokens.communities = append(e.tokens.communities, token.CommunityClaims{CommunityID: community, Contracts: []types.ChainAddress{{ChainID: chain, Address: assetA.Address}}})

	require.NoError(t, e.run(context.Background()))
	require.Equal(t, maxFetchesPerRun, e.lookup.fetches)
	require.Empty(t, e.tokens.settled)
	e.requireNextIn(t, minRetryDelay)

	require.NoError(t, e.run(context.Background()))
	require.Equal(t, community, e.lookup.asked[len(e.lookup.asked)-1])
	require.Equal(t, "unknown", e.tokens.settled[assetA.Address])
}

func TestNoLookupYet(t *testing.T) {
	e := newEnv(t)
	e.SetCommunityLookup(nil)
	require.Error(t, e.run(context.Background()))
	require.Empty(t, e.tokens.settled)
}

func TestUnreadableContractDoesNotHoldBackOthers(t *testing.T) {
	e := newEnv(t)
	noCommunity := common.Address{0xc}
	e.transfers.contracts[chain] = []common.Address{assetB.Address, noCommunity, assetA.Address}
	e.transfers.contracts[999] = []common.Address{{0xd}} // not an active network
	e.claims.failing[assetB.Address] = true
	e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA}, found: true}

	require.ErrorIs(t, e.run(context.Background()), errOffline)
	require.Zero(t, e.tokens.failedReads[assetB.Address], "it could not be reached")
	require.Equal(t, map[common.Address]string{assetA.Address: community, noCommunity: ""}, e.tokens.claims)
	require.Equal(t, "verified", e.tokens.settled[assetA.Address])
	require.Equal(t, 3, e.claims.reads)
}

func TestListedContractIsAskedForItsCommunity(t *testing.T) {
	e := newEnv(t)
	e.transfers.contracts = nil
	later, inactive := common.Address{0xc}, common.Address{0xd}
	e.tokens.unconfirmed = []token.UnconfirmedContract{
		{ChainAddress: types.ChainAddress{ChainID: chain, Address: assetB.Address}},
		{ChainAddress: types.ChainAddress{ChainID: chain, Address: later}, ReadAfter: time.Now().Add(time.Hour)},
		{ChainAddress: types.ChainAddress{ChainID: 999, Address: inactive}, ReadAfter: time.Now().Add(time.Minute)},
	}
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, 1, e.claims.reads)
	e.requireNextIn(t, time.Hour)
	require.Equal(t, community, e.tokens.claims[assetB.Address])
}

func TestOlderHistoryIsSearchedOnceAndResumed(t *testing.T) {
	e := newEnv(t)
	e.transfers.contracts = nil
	e.transfers.count = alchemy.MaxAssetTransfersCount
	e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA, assetB}, found: true}
	e.history.pages = map[uint64]*alchemy.ReceivedTokensPage{
		0: {Contracts: []common.Address{assetA.Address}, NextBlock: 50},
	}

	require.ErrorIs(t, e.run(context.Background()), errOffline)
	require.Equal(t, []uint64{0, 50}, e.history.asked)
	require.Equal(t, "verified", e.tokens.settled[assetA.Address])

	e.history.pages[50] = &alchemy.ReceivedTokensPage{Contracts: []common.Address{assetB.Address}, Last: true}
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, []uint64{0, 50, 50}, e.history.asked)
	require.Equal(t, "verified", e.tokens.settled[assetB.Address])

	require.NoError(t, e.run(context.Background()))
	require.Len(t, e.history.asked, 3)
}

// A spam contract without code, or one no provider can run, gives no answer ever.
func TestUnreadableContractDoesNotStopTheHistory(t *testing.T) {
	for name, reached := range map[string]bool{"no answer": true, "not reached": false} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.transfers.contracts = nil
			e.transfers.count = alchemy.MaxAssetTransfersCount
			e.claims.unreadable[assetA.Address] = reached
			e.claims.failing[assetA.Address] = !reached
			e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA, assetB}, found: true}
			e.history.pages = map[uint64]*alchemy.ReceivedTokensPage{
				0:  {Contracts: []common.Address{assetA.Address}, NextBlock: 50},
				50: {Contracts: []common.Address{assetB.Address}, Last: true},
			}

			err := e.run(context.Background())
			require.Equal(t, reached, err == nil)
			if reached {
				e.requireNextIn(t, 2*time.Hour)
			}
			require.Equal(t, []uint64{0, 50}, e.history.asked)
			require.Equal(t, "verified", e.tokens.settled[assetB.Address])
			require.Equal(t, map[bool]int{true: 1}[reached], e.tokens.failedReads[assetA.Address])

			e.claims.failing[assetA.Address], e.claims.unreadable[assetA.Address] = false, false
			e.tokens.unconfirmed[0].ReadAfter = time.Time{}
			require.NoError(t, e.run(context.Background()))
			require.Len(t, e.history.asked, 2)
			require.Equal(t, "verified", e.tokens.settled[assetA.Address])
		})
	}
}

// A later fetch stores the newest transfers only. The fetch is not repeated, so
// the app may be closed before the others are searched.
func TestSkippedTransfersAreSearched(t *testing.T) {
	e := newEnv(t)
	e.startDelay = time.Hour
	e.transfers.contracts = nil
	e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA, assetB}, found: true}
	require.NoError(t, e.run(context.Background()))
	require.Empty(t, e.history.asked, "the stored transfers are the whole history")

	ctx, cancel := context.WithCancel(context.Background())
	e.Start(ctx)
	e.Feed.Send(walletevent.Event{
		Type: activityfetcher.EventActivityTransfersSkipped, ChainID: chain, Accounts: []common.Address{account},
		EventParams: activityfetcher.SkippedTransfers{FromBlock: 40, ToBlock: 100},
	})
	require.Eventually(t, func() bool {
		scans, err := e.Scans.unfinished(context.Background(), chain, account)
		return err == nil && len(scans) == 1
	}, 5*time.Second, time.Millisecond)
	cancel()

	restarted := NewService(e.Config)
	restarted.SetCommunityLookup(e.lookup)
	restarted.pageGap = 0
	e.Service = restarted
	e.history.pages = map[uint64]*alchemy.ReceivedTokensPage{
		100: {Contracts: []common.Address{assetA.Address}, NextBlock: 60},
		60:  {Contracts: []common.Address{assetB.Address}, NextBlock: 39},
	}
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, []uint64{100, 60}, e.history.asked, "older blocks were searched before")
	require.Equal(t, map[common.Address]string{assetA.Address: "verified", assetB.Address: "verified"}, e.tokens.settled)

	require.NoError(t, e.run(context.Background()))
	require.Len(t, e.history.asked, 2)
}

func TestReceivedTokensAreVerifiedDuringALongSearch(t *testing.T) {
	e := newEnv(t)
	e.transfers.contracts = nil
	e.transfers.count = alchemy.MaxAssetTransfersCount
	e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA, assetB}, found: true}
	e.history.pages = map[uint64]*alchemy.ReceivedTokensPage{0: {Contracts: []common.Address{assetA.Address}, NextBlock: 1000}}
	for block := uint64(1000); block > 1000-2*pagesPerBatch; block-- {
		e.history.pages[block] = &alchemy.ReceivedTokensPage{NextBlock: block - 1}
	}
	last := uint64(1000 - 2*pagesPerBatch)
	e.history.pages[last] = &alchemy.ReceivedTokensPage{Contracts: []common.Address{assetB.Address}, Last: true}
	e.claims.onRead = func() {
		if len(e.history.asked) > pagesPerBatch {
			require.Equal(t, "verified", e.tokens.settled[assetA.Address])
		}
	}

	require.NoError(t, e.run(context.Background()))
	require.Len(t, e.history.asked, 2*pagesPerBatch+2)
	require.Equal(t, 2, e.claims.reads)
	require.Equal(t, "verified", e.tokens.settled[assetB.Address])
}

func TestLongSearchAsksStoreNodesForFewCommunities(t *testing.T) {
	e := newEnv(t)
	e.transfers.count = alchemy.MaxAssetTransfersCount
	e.history.pages = map[uint64]*alchemy.ReceivedTokensPage{0: {NextBlock: 1000}}
	for block := uint64(1000); block > 1000-3*pagesPerBatch; block-- {
		e.history.pages[block] = &alchemy.ReceivedTokensPage{NextBlock: block - 1}
	}
	e.history.pages[1000-3*pagesPerBatch] = &alchemy.ReceivedTokensPage{Last: true}
	for i := 0; i < 5*maxFetchesPerRun; i++ {
		e.tokens.communities = append(e.tokens.communities, token.CommunityClaims{CommunityID: fmt.Sprint(i)})
	}

	require.NoError(t, e.run(context.Background()))
	require.Equal(t, maxFetchesPerRun, e.lookup.fetches)
	e.requireNextIn(t, minRetryDelay)
}

// Nothing is learned about a community while store nodes can't be asked.
func TestUnavailableLookupDoesNotDelayCommunities(t *testing.T) {
	e := newEnv(t)
	e.lookup.fetched.err = fmt.Errorf("%w: offline", tokentypes.ErrCommunityLookupUnavailable)
	for i := 0; i < 3; i++ {
		e.tokens.communities = append(e.tokens.communities, token.CommunityClaims{CommunityID: fmt.Sprint(i)})
	}
	for i := 1; i <= 5; i++ {
		require.ErrorIs(t, e.run(context.Background()), tokentypes.ErrCommunityLookupUnavailable)
		require.Equal(t, i, e.lookup.fetches, "the others can't be asked for either")
	}

	e.tokens.communities = nil
	e.lookup.fetched = lookupResult{}
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, "unknown", e.tokens.settled[assetA.Address])
}

func TestUnreachableNetworkIsLeftForLater(t *testing.T) {
	e := newEnv(t)
	var contracts []common.Address
	for i := byte(1); i <= 20; i++ {
		contract := common.Address{0xff, i}
		contracts = append(contracts, contract)
		e.claims.failing[contract] = true
	}
	e.transfers.contracts[chain] = contracts

	require.ErrorIs(t, e.run(context.Background()), errOffline)
	require.Equal(t, maxUnreached, e.claims.reads)
	require.Len(t, e.tokens.unconfirmed, len(contracts))

	e.claims.failing = nil
	require.NoError(t, e.run(context.Background()))
	require.Empty(t, e.tokens.unconfirmed)
}

func TestShortHistoryIsNotSearched(t *testing.T) {
	e := newEnv(t)
	for _, count := range []int{0, 1, alchemy.MaxAssetTransfersCount} {
		e.transfers.count = count
		require.NoError(t, e.run(context.Background()), count)
	}
	// The first fetch brought all of it: what is stored later came with later fetches.
	require.Empty(t, e.history.asked)
}

func TestStartRunsOnClaimedTokens(t *testing.T) {
	e := newEnv(t)
	e.startDelay, e.eventDelay = time.Hour, 0
	ran := make(chan struct{}, 10)
	e.afterRun = func() { ran <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Start(ctx)

	e.Feed.Send(walletevent.Event{Type: walletevent.EventCommunityAssetClaimed})
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the claim was not looked at")
	}
}

func TestStoppedRunKeepsTheClaimsItRead(t *testing.T) {
	e := newEnv(t)
	e.transfers.contracts[chain] = nil
	for i := byte(1); i <= 2*claimsPerSave; i++ {
		e.transfers.contracts[chain] = append(e.transfers.contracts[chain], common.Address{i})
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.claims.onRead = func() {
		if e.claims.reads == claimsPerSave+1 {
			cancel()
		}
	}
	require.ErrorIs(t, e.run(ctx), context.Canceled)
	require.Len(t, e.tokens.claims, claimsPerSave)
}
