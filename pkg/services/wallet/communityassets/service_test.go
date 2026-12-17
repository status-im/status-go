package communityassets

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"
	"github.com/stretchr/testify/require"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/walletdb"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/params"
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
	unconfirmed []types.ChainAddress
}

func (f *fakeTokens) UnclaimedContracts(_ context.Context, contracts []types.ChainAddress) ([]types.ChainAddress, error) {
	var result []types.ChainAddress
	for _, contract := range contracts {
		if _, ok := f.claims[contract.Address]; !ok {
			result = append(result, contract)
		}
	}
	return result, nil
}

func (f *fakeTokens) UnconfirmedContracts(context.Context) ([]types.ChainAddress, error) {
	return f.unconfirmed, nil
}

func (f *fakeTokens) SaveCommunityClaims(_ context.Context, _ uint64, communityIDs map[common.Address]string) error {
	for address, communityID := range communityIDs {
		f.claims[address] = communityID
	}
	f.unconfirmed = nil
	return nil
}

func (f *fakeTokens) CommunitiesToVerify(context.Context, time.Time) ([]token.CommunityClaims, error) {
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
}

func (f *fakeLookup) StoredCommunityAssets(string) ([]tokentypes.CommunityAsset, bool, error) {
	return f.stored.listed, f.stored.found, f.stored.err
}

func (f *fakeLookup) FetchCommunityAssets(string) ([]tokentypes.CommunityAsset, bool, error) {
	f.fetches++
	return f.fetched.listed, f.fetched.found, f.fetched.err
}

type fakeClaims struct {
	communities map[common.Address]string
	failing     map[common.Address]bool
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
	tokens    *fakeTokens
	lookup    *fakeLookup
	claims    *fakeClaims
	transfers *fakeTransfers
	history   *fakeHistory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db, err := testutils.SetupTestMemorySQLDB(walletdb.DbInitializer{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	e := &env{
		tokens:    &fakeTokens{claims: make(map[common.Address]string), settled: make(map[common.Address]string)},
		lookup:    &fakeLookup{},
		claims:    &fakeClaims{communities: map[common.Address]string{assetA.Address: community, assetB.Address: community}, failing: make(map[common.Address]bool)},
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
			err := e.run(context.Background())
			require.Equal(t, tc.want == "", err != nil, "only an unfinished lookup is retried")
			require.Equal(t, tc.want, e.tokens.settled[assetA.Address])
			require.Equal(t, 1, e.lookup.fetches)
		})
	}
}

func TestFailedLookupIsNotRepeatedAtOnce(t *testing.T) {
	e := newEnv(t)
	e.lookup.fetched.err = errOffline
	require.Error(t, e.run(context.Background()))
	require.Error(t, e.run(context.Background()))
	require.Equal(t, 1, e.lookup.fetches)

	e.retryAt[community] = time.Now().Add(-time.Second)
	e.lookup.fetched = lookupResult{}
	require.NoError(t, e.run(context.Background()))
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
	require.Equal(t, map[common.Address]string{assetA.Address: community, noCommunity: ""}, e.tokens.claims)
	require.Equal(t, "verified", e.tokens.settled[assetA.Address])
	require.Equal(t, 3, e.claims.reads)
}

func TestListedContractIsAskedForItsCommunity(t *testing.T) {
	e := newEnv(t)
	e.transfers.contracts = nil
	e.tokens.unconfirmed = []types.ChainAddress{{ChainID: chain, Address: assetB.Address}}
	require.NoError(t, e.run(context.Background()))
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

func TestHistoryPageIsKeptUntilItsContractsAreRead(t *testing.T) {
	e := newEnv(t)
	e.transfers.contracts = nil
	e.transfers.count = alchemy.MaxAssetTransfersCount
	e.claims.failing[assetA.Address] = true
	e.history.pages = map[uint64]*alchemy.ReceivedTokensPage{0: {Contracts: []common.Address{assetA.Address}, Last: true}}
	require.ErrorIs(t, e.run(context.Background()), errOffline)

	e.claims.failing[assetA.Address] = false
	require.NoError(t, e.run(context.Background()))
	require.Equal(t, community, e.tokens.claims[assetA.Address])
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
