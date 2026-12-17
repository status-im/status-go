package token

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/contracts"
	"github.com/status-im/status-go/internal/contracts/community-tokens/assets"
	"github.com/status-im/status-go/internal/db/appdatabase"
	protocolsqlite "github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/rpc/chain/ethclient"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/services/communitytokens/communitytokensdatabase"
	walletcommon "github.com/status-im/status-go/pkg/services/wallet/common"
	types "github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

const (
	testCommunity  = "0x02aa"
	otherCommunity = "0x02bb"
)

var (
	assetA = tokentypes.CommunityAsset{ChainID: 777, Address: common.Address{0xa}, Name: "Asset A", Symbol: "AAA", Decimals: 18}
	assetB = tokentypes.CommunityAsset{ChainID: 777, Address: common.Address{0xb}, Name: "Asset B", Symbol: "BBB", Decimals: 2}
)

func contractOf(asset tokentypes.CommunityAsset) types.ChainAddress {
	return types.ChainAddress{ChainID: asset.ChainID, Address: asset.Address}
}

// knownToken is an ERC20 of the token lists.
func knownToken(t *testing.T, m *Manager) *types.Token {
	t.Helper()
	require.NoError(t, m.tokensManager.Start(context.Background(), false, nil))
	for _, token := range m.tokensManager.GetTokensByChains([]uint64{walletcommon.EthereumMainnet}) {
		if token.Address != (common.Address{}) {
			return token
		}
	}
	require.Fail(t, "no token in the token lists")
	return nil
}

func visibleCommunityAssets(t *testing.T, m *Manager) map[common.Address]*tokentypes.Token {
	t.Helper()
	tokens, err := m.GetCustoms(true)
	require.NoError(t, err)
	visible := make(map[common.Address]*tokentypes.Token)
	for _, token := range tokens {
		visible[token.Address] = token
	}
	return visible
}

func claimed(t *testing.T, m *Manager, communityID string, assets ...tokentypes.CommunityAsset) CommunityClaims {
	t.Helper()
	claims := CommunityClaims{CommunityID: communityID}
	communityIDs := make(map[common.Address]string)
	for _, asset := range assets {
		communityIDs[asset.Address] = communityID
		claims.Contracts = append(claims.Contracts, contractOf(asset))
	}
	require.NoError(t, m.SaveCommunityClaims(context.Background(), 777, communityIDs))
	return claims
}

// The manager of setupTestTokenDB has no RPC client: any contract call panics.
func TestRegisterCommunityAssetsNeedsNoRPC(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()

	require.NoError(t, m.RegisterCommunityAssets(context.Background(), testCommunity, []tokentypes.CommunityAsset{assetA}, true))

	token := visibleCommunityAssets(t, m)[assetA.Address]
	require.NotNil(t, token)
	require.Equal(t, "Asset A", token.Name)
	require.Equal(t, "AAA", token.Symbol)
	require.Equal(t, uint(18), token.Decimals)
	require.Equal(t, testCommunity, token.CommunityData.ID)
}

func TestRegisterCommunityAssetsNotifiesOnlyOnChange(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.walletFeed = &event.Feed{}
	events := make(chan walletevent.Event, 10)
	sub := m.walletFeed.Subscribe(events)
	defer sub.Unsubscribe()

	listed := []tokentypes.CommunityAsset{assetA, assetB}
	require.NoError(t, m.RegisterCommunityAssets(context.Background(), testCommunity, listed, true))
	select {
	case ev := <-events:
		require.Equal(t, walletevent.EventTokenListsUpdated, ev.Type)
	case <-time.After(5 * time.Second):
		require.Fail(t, "balances are not told about the new tokens")
	}

	require.NoError(t, m.RegisterCommunityAssets(context.Background(), testCommunity, listed, true))
	require.Never(t, func() bool { return len(events) > 0 }, 100*time.Millisecond, 10*time.Millisecond)
}

func TestRegisterCommunityAssetsKeepsTokensOfOthers(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	known := knownToken(t, m)
	fake := tokentypes.CommunityAsset{ChainID: known.ChainID, Address: known.Address, Name: "Fake", Symbol: "FAKE"}
	claimed(t, m, otherCommunity, assetA)

	require.NoError(t, m.RegisterCommunityAssets(context.Background(), testCommunity, []tokentypes.CommunityAsset{fake, assetA}, true))

	require.Empty(t, visibleCommunityAssets(t, m))
	token, err := m.GetTokenByChainAddress(known.ChainID, known.Address)
	require.NoError(t, err)
	require.Equal(t, known.Symbol, token.Symbol)
	require.Nil(t, token.CommunityData)
}

func TestClaimIsHiddenUntilSettled(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	claims := claimed(t, m, testCommunity, assetA, assetB)
	require.Empty(t, visibleCommunityAssets(t, m))

	toVerify, err := m.CommunitiesToVerify(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, toVerify, 1)
	require.Equal(t, testCommunity, toVerify[0].CommunityID)
	require.ElementsMatch(t, claims.Contracts, toVerify[0].Contracts)

	// The community lists A only: B is a false claim.
	require.NoError(t, m.SettleListedClaims(context.Background(), claims, []tokentypes.CommunityAsset{assetA}))
	visible := visibleCommunityAssets(t, m)
	require.Len(t, visible, 1)
	require.Contains(t, visible, assetA.Address)

	toVerify, err = m.CommunitiesToVerify(context.Background(), time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Empty(t, toVerify)

	// The false claim alone is checked again later.
	toVerify, err = m.CommunitiesToVerify(context.Background(), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, toVerify, 1)
	require.Equal(t, []types.ChainAddress{contractOf(assetB)}, toVerify[0].Contracts)

	// A newer description can list it after all.
	require.NoError(t, m.RegisterCommunityAssets(context.Background(), testCommunity, []tokentypes.CommunityAsset{assetA, assetB}, true))
	require.Len(t, visibleCommunityAssets(t, m), 2)
}

func TestUnknownCommunityAssetIsVisible(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.readContractMetadata = func(_ context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
		return &tokentypes.Token{Token: &types.Token{ChainID: chainID, Address: address, Name: "From contract", Symbol: "FC", Decimals: 6}}, nil
	}
	claims := claimed(t, m, testCommunity, assetA)

	require.NoError(t, m.SettleUnknownClaims(context.Background(), claims))

	token := visibleCommunityAssets(t, m)[assetA.Address]
	require.NotNil(t, token)
	require.Equal(t, "FC", token.Symbol)
	require.Equal(t, uint(6), token.Decimals)
	require.Equal(t, testCommunity, token.CommunityData.ID)
	require.Empty(t, token.CommunityData.Name)
}

func TestUnknownClaimStaysUnsettledWithoutMetadata(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.readContractMetadata = func(context.Context, uint64, common.Address) (*tokentypes.Token, error) {
		return nil, errors.New("offline")
	}
	claims := claimed(t, m, testCommunity, assetA)

	require.Error(t, m.SettleUnknownClaims(context.Background(), claims))

	require.Empty(t, visibleCommunityAssets(t, m))
	toVerify, err := m.CommunitiesToVerify(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, toVerify, 1)
}

func TestUnclaimedContracts(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	noCommunity := types.ChainAddress{ChainID: 777, Address: common.Address{0xc}}
	known := knownToken(t, m)
	listedToken := types.ChainAddress{ChainID: known.ChainID, Address: known.Address}
	fresh := types.ChainAddress{ChainID: 777, Address: common.Address{0xd}}
	require.NoError(t, m.SaveCommunityClaims(context.Background(), 777, map[common.Address]string{
		assetA.Address:      testCommunity,
		noCommunity.Address: "",
	}))

	unclaimed, err := m.UnclaimedContracts(context.Background(), []types.ChainAddress{contractOf(assetA), noCommunity, listedToken, fresh, fresh})
	require.NoError(t, err)
	require.Equal(t, []types.ChainAddress{fresh}, unclaimed)

	toVerify, err := m.CommunitiesToVerify(context.Background(), time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, toVerify, 1, "a contract naming no community is not verified")
}

// A community may list a token that another community minted.
func TestContractDecidesItsCommunity(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, m.RegisterCommunityAssets(ctx, otherCommunity, []tokentypes.CommunityAsset{assetA, assetB}, true))
	require.ElementsMatch(t, []types.ChainAddress{contractOf(assetA), contractOf(assetB)}, unconfirmedContracts(t, m))

	require.NoError(t, m.SaveCommunityClaims(ctx, 777, map[common.Address]string{assetA.Address: testCommunity, assetB.Address: ""}))

	require.Empty(t, unconfirmedContracts(t, m))
	require.Empty(t, visibleCommunityAssets(t, m))
	customs, err := m.GetCustoms(false)
	require.NoError(t, err)
	require.Empty(t, customs, "a dropped community token is no ordinary token")

	require.NoError(t, m.RegisterCommunityAssets(ctx, otherCommunity, []tokentypes.CommunityAsset{assetA, assetB}, true))
	require.Empty(t, visibleCommunityAssets(t, m), "listing it again changes nothing")

	require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, []tokentypes.CommunityAsset{assetA}, true))
	require.Equal(t, testCommunity, visibleCommunityAssets(t, m)[assetA.Address].CommunityData.ID)
	require.Empty(t, unconfirmedContracts(t, m), "the contract is read once")
}

func unconfirmedContracts(t *testing.T, m *Manager) []types.ChainAddress {
	t.Helper()
	unconfirmed, err := m.UnconfirmedContracts(context.Background())
	require.NoError(t, err)
	var contracts []types.ChainAddress
	for _, contract := range unconfirmed {
		contracts = append(contracts, contract.ChainAddress)
	}
	return contracts
}

func ordinaryCustoms(t *testing.T, m *Manager) map[common.Address]*tokentypes.Token {
	t.Helper()
	tokens, err := m.GetCustoms(false)
	require.NoError(t, err)
	customs := make(map[common.Address]*tokentypes.Token)
	for _, token := range tokens {
		customs[token.Address] = token
	}
	return customs
}

// Any community may list the contract of a token the user added.
func TestListedCustomTokenIsKeptUntilItsContractNamesTheCommunity(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		names     string
		ordinary  bool
		community bool
	}{
		"not read yet":            {names: "-", ordinary: true},
		"names no community":      {names: "", ordinary: true},
		"names another community": {names: otherCommunity},
		"names the community":     {names: testCommunity, community: true},
	} {
		t.Run(name, func(t *testing.T) {
			m, cleanup := setupTestTokenDB(t)
			defer cleanup()
			require.NoError(t, m.UpsertCustom(tokentypes.Token{Token: &types.Token{ChainID: assetA.ChainID, Address: assetA.Address, Name: "Mine", Symbol: "MINE", Decimals: 6}}))
			listed := []tokentypes.CommunityAsset{assetA}

			require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, listed, true))
			require.Equal(t, []types.ChainAddress{contractOf(assetA)}, unconfirmedContracts(t, m))
			if tc.names != "-" {
				require.NoError(t, m.SaveCommunityClaims(ctx, assetA.ChainID, map[common.Address]string{assetA.Address: tc.names}))
			}
			require.NoError(t, m.SettleListedClaims(ctx, CommunityClaims{CommunityID: testCommunity, Contracts: []types.ChainAddress{contractOf(assetA)}}, listed))

			customs, visible := ordinaryCustoms(t, m), visibleCommunityAssets(t, m)
			require.Len(t, visible, map[bool]int{true: 1}[tc.community])
			if !tc.ordinary {
				require.Empty(t, customs)
				return
			}
			require.Contains(t, customs, assetA.Address)
			require.Equal(t, "MINE", customs[assetA.Address].Symbol)
			require.Equal(t, uint(6), customs[assetA.Address].Decimals)
		})
	}
}

func TestUnreadContractIsReadAgainLater(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	readAfter := func() time.Time {
		unconfirmed, err := m.UnconfirmedContracts(ctx)
		require.NoError(t, err)
		require.Len(t, unconfirmed, 1)
		require.Equal(t, contractOf(assetA), unconfirmed[0].ChainAddress)
		return unconfirmed[0].ReadAfter
	}

	// No provider could be reached: it can be read at once.
	require.NoError(t, m.SaveUnreadContracts(ctx, assetA.ChainID, map[common.Address]bool{assetA.Address: false}))
	require.True(t, readAfter().Before(time.Now()))
	unclaimed, err := m.UnclaimedContracts(ctx, []types.ChainAddress{contractOf(assetA)})
	require.NoError(t, err)
	require.Empty(t, unclaimed)
	toVerify, err := m.CommunitiesToVerify(ctx, time.Now().Add(time.Hour))
	require.NoError(t, err)
	require.Empty(t, toVerify)

	var last time.Duration
	for i := 0; i < 12; i++ {
		require.NoError(t, m.SaveUnreadContracts(ctx, assetA.ChainID, map[common.Address]bool{assetA.Address: true}))
		delay := time.Until(readAfter())
		require.GreaterOrEqual(t, delay, last-time.Minute)
		last = delay
	}
	require.InDelta(t, maxReadDelay.Hours(), last.Hours(), 0.1)

	before := readAfter()
	require.NoError(t, m.SaveUnreadContracts(ctx, assetA.ChainID, map[common.Address]bool{assetA.Address: false}))
	require.Equal(t, before, readAfter())

	require.NoError(t, m.SaveCommunityClaims(ctx, assetA.ChainID, map[common.Address]string{assetA.Address: testCommunity}))
	require.Empty(t, unconfirmedContracts(t, m))
	toVerify, err = m.CommunitiesToVerify(ctx, time.Time{})
	require.NoError(t, err)
	require.Len(t, toVerify, 1)
}

func TestOnlyClaimedContractsAreRegisteredWhenSettled(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	claims := claimed(t, m, testCommunity, assetA)

	require.NoError(t, m.SettleListedClaims(context.Background(), claims, []tokentypes.CommunityAsset{assetA, assetB}))

	visible := visibleCommunityAssets(t, m)
	require.Len(t, visible, 1)
	require.Contains(t, visible, assetA.Address)
}

func TestStoredTokenOfAnotherCommunityIsLeftOut(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	claims := claimed(t, m, testCommunity, assetA)
	require.NoError(t, m.SettleListedClaims(context.Background(), claims, []tokentypes.CommunityAsset{assetA}))
	storeCommunityToken(t, m, otherCommunity, assetA)

	visible := visibleCommunityAssets(t, m)
	require.Len(t, visible, 1)
	require.Equal(t, testCommunity, visible[assetA.Address].CommunityData.ID)
}

// Contracts older than baseTokenURI name no community, yet their community lists them.
func TestStoredTokenWithoutClaimIsKept(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	require.NoError(t, m.SaveCommunityClaims(context.Background(), assetA.ChainID, map[common.Address]string{assetA.Address: ""}))
	storeCommunityToken(t, m, testCommunity, assetA)
	require.Len(t, visibleCommunityAssets(t, m), 1)
}

type revertError struct{}

func (revertError) Error() string  { return "execution reverted" }
func (revertError) ErrorCode() int { return 3 }

func TestUnknownClaimOfNoTokenIsFalse(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.readContractMetadata = func(context.Context, uint64, common.Address) (*tokentypes.Token, error) {
		return nil, revertError{}
	}
	claims := claimed(t, m, testCommunity, assetA)

	require.NoError(t, m.SettleUnknownClaims(context.Background(), claims))

	require.Empty(t, visibleCommunityAssets(t, m))
	toVerify, err := m.CommunitiesToVerify(context.Background(), time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Empty(t, toVerify)
}

func TestClaimVerifiedMeanwhileIsNotSettledOtherwise(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	claims := claimed(t, m, testCommunity, assetA)
	m.readContractMetadata = func(_ context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
		require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, []tokentypes.CommunityAsset{assetA}, true))
		return &tokentypes.Token{Token: &types.Token{ChainID: chainID, Address: address, Symbol: "FC"}}, nil
	}

	require.NoError(t, m.SettleUnknownClaims(ctx, claims))
	require.Equal(t, "AAA", visibleCommunityAssets(t, m)[assetA.Address].Symbol)

	require.NoError(t, m.SettleListedClaims(ctx, claims, nil))
	require.Len(t, visibleCommunityAssets(t, m), 1)
}

// A description can arrive after its community was looked up and not found.
func TestDescriptionSettlesOpenClaims(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	m.readContractMetadata = func(_ context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
		return &tokentypes.Token{Token: &types.Token{ChainID: chainID, Address: address, Symbol: "?"}}, nil
	}
	claims := claimed(t, m, testCommunity, assetA, assetB)
	require.NoError(t, m.SettleUnknownClaims(ctx, claims))
	require.Len(t, visibleCommunityAssets(t, m), 2)

	require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, []tokentypes.CommunityAsset{assetB}, false))

	visible := visibleCommunityAssets(t, m)
	require.Len(t, visible, 1)
	require.Equal(t, assetB.Symbol, visible[assetB.Address].Symbol)
	require.Equal(t, []CommunityClaims{{CommunityID: testCommunity, Contracts: []types.ChainAddress{contractOf(assetA)}}}, toVerify(t, m, time.Time{}))
}

func toVerify(t *testing.T, m *Manager, recheckBefore time.Time) []CommunityClaims {
	t.Helper()
	claims, err := m.CommunitiesToVerify(context.Background(), recheckBefore)
	require.NoError(t, err)
	return claims
}

// The stored description is registered at each login, and can be older than a token.
func TestOldDescriptionSettlesNoClaimAsFalse(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	old := []tokentypes.CommunityAsset{assetB}
	claims := claimed(t, m, testCommunity, assetA)

	require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, old, false))
	require.Equal(t, []CommunityClaims{claims}, toVerify(t, m, time.Time{}))

	require.NoError(t, m.SettleListedClaims(ctx, claims, old))
	for login := 0; login < 5; login++ {
		require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, old, false))
	}
	require.Empty(t, toVerify(t, m, time.Time{}))
	require.Equal(t, []CommunityClaims{claims}, toVerify(t, m, time.Now().Add(time.Minute)), "logins don't put off the next check")

	require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, []tokentypes.CommunityAsset{assetA, assetB}, false))
	require.Contains(t, visibleCommunityAssets(t, m), assetA.Address)
}

func TestUnknownCommunityWithUnverifiedOwnerIsHidden(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	m.readContractMetadata = func(_ context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
		return &tokentypes.Token{Token: &types.Token{ChainID: chainID, Address: address, Symbol: "?"}}, nil
	}
	require.NoError(t, m.SettleUnknownClaims(ctx, claimed(t, m, testCommunity, assetA)))
	require.Len(t, visibleCommunityAssets(t, m), 1)

	require.NoError(t, m.HideUnknownCommunityAssets(ctx, testCommunity))

	require.Empty(t, visibleCommunityAssets(t, m))
	toVerify, err := m.CommunitiesToVerify(ctx, time.Time{})
	require.NoError(t, err)
	require.Len(t, toVerify, 1)
}

func TestAssetsOfUnfollowedCommunityAreLimited(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	asset := func(i int) tokentypes.CommunityAsset {
		return tokentypes.CommunityAsset{ChainID: assetA.ChainID, Address: common.BigToAddress(big.NewInt(int64(i))), Symbol: "T"}
	}
	var first, second []tokentypes.CommunityAsset
	for i := 1; i <= maxUnfollowedAssets+5; i++ {
		first = append(first, asset(i))
		second = append(second, asset(1000+i))
	}
	received := second[len(second)-1]
	claimed(t, m, testCommunity, received)

	require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, first, false))
	registered := visibleCommunityAssets(t, m)
	require.Len(t, registered, maxUnfollowedAssets)
	read := make(map[common.Address]string)
	for address := range registered {
		read[address] = testCommunity
	}
	require.NoError(t, m.SaveCommunityClaims(ctx, assetA.ChainID, read))
	require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, second, false))
	visible := visibleCommunityAssets(t, m)
	require.Len(t, visible, maxUnfollowedAssets+1)
	require.Contains(t, visible, received.Address)

	require.NoError(t, m.RegisterCommunityAssets(ctx, testCommunity, first, true))
	require.Len(t, visibleCommunityAssets(t, m), len(first)+1)
}

// Any community can list the contract of another one before it is read.
func TestStoredTokenIsKeptUntilItsContractNamesAnotherCommunity(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, m.RegisterCommunityAssets(ctx, otherCommunity, []tokentypes.CommunityAsset{assetA}, true))
	storeCommunityToken(t, m, testCommunity, assetA)
	require.Equal(t, testCommunity, visibleCommunityAssets(t, m)[assetA.Address].CommunityData.ID)
}

func TestStoredTokenDoesNotReplaceCustomToken(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	require.NoError(t, m.UpsertCustom(tokentypes.Token{Token: &types.Token{ChainID: assetA.ChainID, Address: assetA.Address, Symbol: "MINE"}}))
	storeCommunityToken(t, m, testCommunity, assetA)
	require.Empty(t, visibleCommunityAssets(t, m))
	require.Contains(t, ordinaryCustoms(t, m), assetA.Address)
}

func TestClaimStaysOpenWhenNoCodeIsFound(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.readContractMetadata = func(context.Context, uint64, common.Address) (*tokentypes.Token, error) {
		return nil, bind.ErrNoCode
	}
	require.Error(t, m.SettleUnknownClaims(context.Background(), claimed(t, m, testCommunity, assetA)))
	toVerify, err := m.CommunitiesToVerify(context.Background(), time.Time{})
	require.NoError(t, err)
	require.Len(t, toVerify, 1)
}

func TestSettledClaimsAreCheckedLessAndLess(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	ctx := context.Background()
	claims := claimed(t, m, testCommunity, assetA)
	due := func(days int) bool {
		toVerify, err := m.CommunitiesToVerify(ctx, time.Now().Add(time.Duration(days-1)*24*time.Hour+time.Minute))
		require.NoError(t, err)
		return len(toVerify) == 1
	}
	for checks := 1; checks <= 10; checks++ {
		require.NoError(t, m.SettleListedClaims(ctx, claims, nil))
		days := min(checks, 7)
		require.False(t, due(days-1), checks)
		require.True(t, due(days), checks)
	}
}

func TestCommunityIDFromTokenURI(t *testing.T) {
	for _, uri := range []string{"", "/", "a", "z", "f", "0", "0x", "a/", "0x/", "fe", "zz", "\xff", "https://example.invalid/1"} {
		require.Empty(t, CommunityIDFromTokenURI(uri), uri)
	}
}

func TestUntrustedMetadataIsBounded(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	long := strings.Repeat("é", 10*maxMetadataLength)
	named, invalid := assetA, assetB
	named.Name, named.Symbol = long, long
	invalid.Decimals = 256

	require.NoError(t, m.RegisterCommunityAssets(context.Background(), testCommunity, []tokentypes.CommunityAsset{named, invalid}, true))

	visible := visibleCommunityAssets(t, m)
	require.Len(t, visible, 1)
	require.Equal(t, strings.Repeat("é", maxMetadataLength), visible[assetA.Address].Name)
	require.Equal(t, strings.Repeat("é", maxMetadataLength), visible[assetA.Address].Symbol)
}

func TestFindOrCreateReturnsUnsettledClaimWithoutCommunity(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	_, err := m.walletDB.Exec("INSERT INTO tokens (network_id,address,name,symbol,decimals,community_id) VALUES (?,?,?,?,?,?)",
		assetA.ChainID, assetA.Address, assetA.Name, assetA.Symbol, assetA.Decimals, testCommunity)
	require.NoError(t, err)
	claimed(t, m, testCommunity, assetA)

	token, err := m.FindOrCreateTokenByAddress(context.Background(), assetA.ChainID, assetA.Address)
	require.NoError(t, err)
	require.Equal(t, "AAA", token.Symbol)
	require.Nil(t, token.CommunityData)
}

func TestFindOrCreateReadsClaimedContractNeverStored(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.readContractMetadata = func(_ context.Context, chainID uint64, address common.Address) (*tokentypes.Token, error) {
		return &tokentypes.Token{Token: &types.Token{ChainID: chainID, Address: address, Symbol: "FC", Decimals: 6}}, nil
	}
	claimed(t, m, testCommunity, assetA)

	token, err := m.FindOrCreateTokenByAddress(context.Background(), assetA.ChainID, assetA.Address)
	require.NoError(t, err)
	require.Equal(t, "FC", token.Symbol)
	require.Nil(t, token.CommunityData)
	require.Empty(t, visibleCommunityAssets(t, m))
}

func TestConfiguredCommunityTokenIsTrusted(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	require.NoError(t, m.UpsertCustom(tokentypes.Token{
		Token:         &types.Token{ChainID: assetA.ChainID, Address: assetA.Address, Symbol: assetA.Symbol},
		CommunityData: &tokentypes.CommunityData{ID: testCommunity},
	}))
	require.Len(t, visibleCommunityAssets(t, m), 1)
	require.Empty(t, unconfirmedContracts(t, m))
}

type symbolImageBuilder struct{}

func (symbolImageBuilder) MakeCommunityTokenImagesURL(_ string, _ uint64, symbol string) string {
	return "https://localhost/" + symbol
}

// storeCommunityToken adds a row to community_tokens, as the communities do.
func storeCommunityToken(t *testing.T, m *Manager, communityID string, asset tokentypes.CommunityAsset) {
	t.Helper()
	appDB, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, appDB.Close()) })
	require.NoError(t, protocolsqlite.Migrate(appDB))
	_, err = appDB.Exec(`INSERT INTO community_tokens (community_id, address, type, name, symbol, description, supply_str, infinite_supply, transferable, remote_self_destruct, chain_id, deploy_state, image_base64, decimals)
		VALUES (?, ?, 1, ?, ?, '', '1', 0, 1, 0, ?, 2, 'image', ?)`, communityID, asset.Address.Hex(), asset.Name, asset.Symbol, asset.ChainID, asset.Decimals)
	require.NoError(t, err)
	m.communityTokensDB = communitytokensdatabase.NewCommunityTokensDatabase(appDB)
}

func TestCommunityAssetHasImageOnceStored(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.communityTokenImageBuilder = symbolImageBuilder{}

	require.NoError(t, m.RegisterCommunityAssets(context.Background(), testCommunity, []tokentypes.CommunityAsset{assetA, assetB}, true))
	storeCommunityToken(t, m, testCommunity, assetA)

	visible := visibleCommunityAssets(t, m)
	require.Equal(t, "https://localhost/AAA", visible[assetA.Address].LogoURI)
	require.NotNil(t, visible[assetB.Address])
	require.Empty(t, visible[assetB.Address].LogoURI)
}

func TestCommunityTokensStoredRefreshesTokenLists(t *testing.T) {
	m, cleanup := setupTestTokenDB(t)
	defer cleanup()
	m.walletFeed = &event.Feed{}
	events := make(chan walletevent.Event, 1)
	sub := m.walletFeed.Subscribe(events)
	defer sub.Unsubscribe()

	m.CommunityTokensStored()

	select {
	case ev := <-events:
		require.Equal(t, walletevent.EventTokenListsUpdated, ev.Type)
	case <-time.After(time.Second):
		require.Fail(t, "token lists were not announced")
	}
}

// metadataClient answers name() and symbol(), and decimals() as set.
type metadataClient struct {
	ethclient.EthClientInterface
	name        []byte
	nameErr     error
	decimals    []byte
	decimalsErr error
}

func (c metadataClient) EthClient(uint64) (ethclient.EthClientInterface, error) { return c, nil }

func (c metadataClient) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return []byte{1}, nil
}

func (c metadataClient) CallContract(_ context.Context, call ethereum.CallMsg, _ *big.Int) ([]byte, error) {
	contractABI, err := assets.AssetsMetaData.GetAbi()
	if err != nil {
		return nil, err
	}
	method, err := contractABI.MethodById(call.Data)
	if err != nil {
		return nil, err
	}
	if method.Name == "name" && (c.name != nil || c.nameErr != nil) {
		return c.name, c.nameErr
	}
	if method.Name == "decimals" {
		return c.decimals, c.decimalsErr
	}
	return method.Outputs.Pack("text")
}

func TestReadCommunityTokenMetadata(t *testing.T) {
	for name, tc := range map[string]struct {
		client   metadataClient
		decimals uint
		fails    bool
	}{
		"ERC20":                    {client: metadataClient{decimals: common.LeftPadBytes([]byte{18}, 32)}, decimals: 18},
		"ERC721 reverts":           {client: metadataClient{decimalsErr: errors.New("execution reverted")}},
		"decimals can not be read": {client: metadataClient{decimalsErr: errors.New("offline")}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &Manager{ContractMaker: contracts.NewContractMaker(tc.client)}
			token, err := m.readCommunityTokenMetadata(context.Background(), 777, assetA.Address)
			require.Equal(t, tc.fails, err != nil, "%v", err)
			if !tc.fails {
				require.Equal(t, "text", token.Symbol)
				require.Equal(t, tc.decimals, token.Decimals)
			}
		})
	}
}

func TestClaimOfContractWithoutUsableNameIsFalse(t *testing.T) {
	for name, tc := range map[string]struct {
		client metadataClient
		open   bool
	}{
		"no output":      {client: metadataClient{name: []byte{}}},
		"output cut off": {client: metadataClient{name: common.LeftPadBytes([]byte{32}, 32)}},
		"huge offset":    {client: metadataClient{name: bytes.Repeat([]byte{0xff}, 64)}},
		"invalid opcode": {client: metadataClient{nameErr: errors.New("invalid opcode: opcode 0xfe not defined")}},
		"offline":        {client: metadataClient{nameErr: errors.New("offline")}, open: true},
	} {
		t.Run(name, func(t *testing.T) {
			m, cleanup := setupTestTokenDB(t)
			defer cleanup()
			m.ContractMaker = contracts.NewContractMaker(tc.client)
			m.readContractMetadata = m.readCommunityTokenMetadata

			err := m.SettleUnknownClaims(context.Background(), claimed(t, m, testCommunity, assetA))
			require.Equal(t, tc.open, err != nil, "%v", err)
			require.Equal(t, tc.open, len(toVerify(t, m, time.Time{})) == 1)
			require.Empty(t, visibleCommunityAssets(t, m))
		})
	}
}
