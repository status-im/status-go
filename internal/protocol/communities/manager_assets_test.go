package communities

import (
	"context"
	"errors"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/status-im/status-go/internal/protocol/protobuf"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

const (
	unreadableChain = uint64(1)
	readableChain   = uint64(10)
	assetAddress    = "0x0000000000000000000000000000000000000001"
)

var listedMetadata = []*protobuf.CommunityTokenMetadata{
	{
		TokenType: protobuf.CommunityTokenType_ERC20, Name: "Asset", Symbol: "AST", Decimals: 18,
		ContractAddresses: map[uint64]string{unreadableChain: assetAddress, readableChain: assetAddress},
	},
	{
		TokenType: protobuf.CommunityTokenType_ERC721, Name: "Collectible", Symbol: "COL",
		ContractAddresses: map[uint64]string{readableChain: "0x0000000000000000000000000000000000000002"},
	},
}

var listedAssets = []tokentypes.CommunityAsset{
	{ChainID: unreadableChain, Address: gethcommon.HexToAddress(assetAddress), Name: "Asset", Symbol: "AST", Decimals: 18},
	{ChainID: readableChain, Address: gethcommon.HexToAddress(assetAddress), Name: "Asset", Symbol: "AST", Decimals: 18},
	{ChainID: readableChain, Address: gethcommon.HexToAddress("0x2"), Name: "Collectible", Symbol: "COL"},
}

type partlyReadableTokens struct {
	CommunityTokensServiceInterface
}

func (partlyReadableTokens) GetAssetContractData(_ context.Context, chainID uint64, _ string) (*AssetContractData, error) {
	if chainID == unreadableChain {
		return nil, errors.New("no RPC provider")
	}
	return &AssetContractData{}, nil
}

func (partlyReadableTokens) GetCollectibleContractData(context.Context, uint64, string) (*CollectibleContractData, error) {
	return &CollectibleContractData{}, nil
}

func TestDescriptionRegistersItsAssets(t *testing.T) {
	tokens := &testTokenManager{registered: make(chan registeredAssets, 10)}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens))
	description := proto.CloneOf(community.Description())
	description.Clock++
	description.CommunityTokensMetadata = listedMetadata

	_, err := m.handleCommunityDescriptionMessageCommon(community, description, nil, nil)
	require.NoError(t, err)

	registered := awaitShutdownResult(t, tokens.registered)
	require.Equal(t, community.IDString(), registered.communityID)
	require.ElementsMatch(t, listedAssets, registered.assets)
	require.NoError(t, m.Stop())
}

func storeListedTokens(t *testing.T, m *Manager, community *Community) {
	t.Helper()
	for _, metadata := range listedMetadata {
		_, err := community.AddCommunityTokensMetadata(metadata)
		require.NoError(t, err)
	}
	require.NoError(t, m.SaveCommunity(community))
}

func TestUnreadableTokenDoesNotHoldBackOthers(t *testing.T) {
	m, community := newShutdownTestManager(t, nil, nil, WithCommunityTokensService(partlyReadableTokens{}))
	storeListedTokens(t, m, community)

	added, err := m.handleCommunityTokensMetadata(community)
	require.Error(t, err)
	require.Equal(t, 2, added)
	tokens, err := m.GetCommunityTokens(community.IDString())
	require.NoError(t, err)
	require.Len(t, tokens, 2)
	for _, token := range tokens {
		require.Equal(t, int(readableChain), token.ChainID)
	}
}

// A profile paired without RPC providers stored descriptions only.
func TestStartRegistersAssetsOfStoredCommunities(t *testing.T) {
	delay := restoreCommunityTokensDelay
	restoreCommunityTokensDelay = 0
	t.Cleanup(func() { restoreCommunityTokensDelay = delay })
	tokens := &testTokenManager{registered: make(chan registeredAssets, 10)}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens), WithCommunityTokensService(partlyReadableTokens{}))
	storeListedTokens(t, m, community)
	subscription := m.Subscribe()

	require.NoError(t, m.Start())

	registered := awaitShutdownResult(t, tokens.registered)
	require.Equal(t, community.IDString(), registered.communityID)
	require.ElementsMatch(t, listedAssets, registered.assets)
	for event := awaitShutdownResult(t, subscription); event.CommunityTokensMetadataLoaded == nil; {
		event = awaitShutdownResult(t, subscription)
	}
	stored, err := m.GetCommunityTokens(community.IDString())
	require.NoError(t, err)
	require.Len(t, stored, 2)
	require.NoError(t, m.Stop())
}

func TestStoredTokensAreAnnouncedToTheWallet(t *testing.T) {
	tokens := &testTokenManager{}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens), WithCommunityTokensService(partlyReadableTokens{}))
	storeListedTokens(t, m, community)

	m.loadCommunityTokensMetadata(community, true)
	require.EqualValues(t, 1, tokens.stored.Load())

	m.loadCommunityTokensMetadata(community, true)
	require.EqualValues(t, 1, tokens.stored.Load(), "nothing new was stored")
}
