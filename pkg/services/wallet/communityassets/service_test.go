package communityassets

import (
	"context"
	"encoding/json"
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
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/wallet/activityfetcher"
	"github.com/status-im/status-go/pkg/services/wallet/collectibles"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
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

// fakeHoldings serves the tokens held on each network.
type fakeHoldings struct {
	held  map[uint64][]common.Address
	err   error
	asked int
}

func (f *fakeHoldings) HeldTokenContracts(_ context.Context, chainID uint64, _ common.Address) ([]common.Address, error) {
	f.asked++
	return f.held[chainID], f.err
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
	next     time.Time
	tokens   *fakeTokens
	lookup   *fakeLookup
	claims   *fakeClaims
	holdings *fakeHoldings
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
	e := &env{
		tokens:   &fakeTokens{claims: make(map[common.Address]string), settled: make(map[common.Address]string), failedReads: make(map[common.Address]int)},
		lookup:   &fakeLookup{},
		claims:   &fakeClaims{communities: map[common.Address]string{assetA.Address: community, assetB.Address: community}, failing: make(map[common.Address]bool), unreadable: make(map[common.Address]bool)},
		holdings: &fakeHoldings{held: map[uint64][]common.Address{chain: {assetA.Address}}},
	}
	e.Service = NewService(Config{
		Tokens: e.tokens, Claims: e.claims, Holdings: e.holdings,
		Networks: fakeNetworks{}, Accounts: fakeAccounts{}, Feed: &event.Feed{},
	})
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
	e.holdings.held[chain] = []common.Address{assetB.Address, noCommunity, assetA.Address}
	e.holdings.held[999] = []common.Address{{0xd}} // not an active network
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
	e.holdings.held = nil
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
	e.holdings.held[chain] = contracts

	require.ErrorIs(t, e.run(context.Background()), errOffline)
	require.Equal(t, maxUnreached, e.claims.reads)
	require.Len(t, e.tokens.unconfirmed, len(contracts))

	e.claims.failing = nil
	require.NoError(t, e.run(context.Background()))
	require.Empty(t, e.tokens.unconfirmed)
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
	e.holdings.held[chain] = nil
	for i := byte(1); i <= 2*claimsPerSave; i++ {
		e.holdings.held[chain] = append(e.holdings.held[chain], common.Address{i})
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

func TestHeldTokensAreAskedForAgainAfterNewTransfers(t *testing.T) {
	e := newEnv(t)
	e.startDelay, e.eventDelay = time.Hour, 0
	ran := make(chan struct{}, 10)
	e.afterRun = func() { ran <- struct{}{} }
	e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA, assetB}, found: true}

	require.NoError(t, e.run(context.Background()))
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, 1, e.holdings.asked)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Start(ctx)
	e.holdings.held[chain] = append(e.holdings.held[chain], assetB.Address)
	for _, ev := range []walletevent.Event{
		{Type: activityfetcher.EventActivityNewTransfersDetected, ChainID: 999, Accounts: []common.Address{account}},
		{Type: activityfetcher.EventActivityNewTransfersDetected, ChainID: chain, Accounts: []common.Address{{0x2}}},
		{Type: activityfetcher.EventActivityNewTransfersDetected, ChainID: chain, Accounts: []common.Address{account}},
	} {
		e.Feed.Send(ev)
	}
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		require.Fail(t, "new transfers were not looked at")
	}
	cancel()
	require.Eventually(t, func() bool { return e.runMu.TryLock() }, 5*time.Second, time.Millisecond)
	e.runMu.Unlock()
	require.Equal(t, 2, e.holdings.asked)
	require.Equal(t, "verified", e.tokens.settled[assetB.Address])
}

// What could be read is used, and the rest is asked for again.
func TestHoldingsAreAskedForUntilTheyAreRead(t *testing.T) {
	e := newEnv(t)
	e.holdings.err = errOffline
	require.ErrorIs(t, e.run(context.Background()), errOffline)
	require.Equal(t, 1, e.claims.reads)

	e.holdings.err = nil
	require.NoError(t, e.run(context.Background()))
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, 2, e.holdings.asked)
	require.Equal(t, 1, e.claims.reads)
}

func TestHeldTokensAreAskedForAgainAfterNewCollectibles(t *testing.T) {
	added, err := json.Marshal(collectibles.OwnershipUpdateMessage{Added: []thirdparty.CollectibleUniqueID{{}}})
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		event   walletevent.EventType
		message string
		asked   int
	}{
		"added":                    {event: collectibles.EventCollectiblesOwnershipUpdateFinished, message: string(added), asked: 2},
		"unchanged":                {event: collectibles.EventCollectiblesOwnershipUpdateFinished, message: `{}`, asked: 1},
		"added on the first load":  {event: collectibles.EventCollectiblesOwnershipUpdatePartial, message: string(added), asked: 2},
		"nothing on the next page": {event: collectibles.EventCollectiblesOwnershipUpdatePartial, message: `{}`, asked: 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.startDelay, e.eventDelay = time.Hour, 0
			ran := make(chan struct{}, 10)
			e.afterRun = func() { ran <- struct{}{} }
			require.NoError(t, e.run(context.Background()))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e.Start(ctx)
			e.Feed.Send(walletevent.Event{Type: tc.event, ChainID: chain, Accounts: []common.Address{account}, Message: tc.message})
			e.Feed.Send(walletevent.Event{Type: walletevent.EventCommunityAssetClaimed})
			select {
			case <-ran:
			case <-time.After(5 * time.Second):
				require.Fail(t, "no run")
			}
			cancel()
			require.Eventually(t, func() bool { return e.runMu.TryLock() }, 5*time.Second, time.Millisecond)
			e.runMu.Unlock()
			require.Equal(t, tc.asked, e.holdings.asked)
		})
	}
}

func TestContractDueDuringRunIsReadSoon(t *testing.T) {
	e := newEnv(t)
	unread := token.UnconfirmedContract{ChainAddress: types.ChainAddress{ChainID: chain, Address: assetB.Address}, ReadAfter: time.Now().Add(time.Hour)}
	e.tokens.unconfirmed = []token.UnconfirmedContract{unread}
	e.claims.onRead = func() { e.tokens.unconfirmed[0].ReadAfter = time.Now().Add(-time.Second) }

	require.NoError(t, e.run(context.Background()))

	e.requireNextIn(t, minRetryDelay)
}

func TestStoredDescriptionVerifiesWhatItLists(t *testing.T) {
	e := newEnv(t)
	e.holdings.held[chain] = []common.Address{assetA.Address, assetB.Address}
	e.lookup.stored = lookupResult{listed: []tokentypes.CommunityAsset{assetA}, found: true}
	e.lookup.fetched = lookupResult{err: errOffline}

	require.NoError(t, e.run(context.Background()))

	require.Equal(t, "verified", e.tokens.settled[assetA.Address])
	require.Empty(t, e.tokens.settled[assetB.Address])
	require.Equal(t, 1, e.lookup.fetches)
}

func TestUnreachableContractIsRetriedLessAndLess(t *testing.T) {
	e := newEnv(t)
	e.claims.failing[assetA.Address] = true

	require.Error(t, e.run(context.Background()))

	e.requireNextIn(t, recheckInterval)
}
