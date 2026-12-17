package communities

import (
	"context"
	"errors"
	"math/big"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/status-im/status-go/internal/crypto"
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

	added, err := m.handleCommunityTokensMetadata(community, false)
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

// Events are handled with the community locked, so an outage must not be waited
// for once per token.
func TestEventsStopAtTheFirstUnreadableToken(t *testing.T) {
	service := &countingTokensService{err: errors.New("no RPC provider")}
	tokens := &testTokenManager{}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens), WithCommunityTokensService(service))
	storeListedTokens(t, m, community)
	description, err := community.ToProtocolMessageBytes()
	require.NoError(t, err)
	noEvents := func() error {
		_, err := m.handleCommunityEventsAndMetadata(community, &CommunityEventsMessage{CommunityID: community.ID(), EventsBaseCommunityDescription: description}, nil)
		return err
	}

	require.Error(t, noEvents())
	require.Equal(t, 1, service.calls)
	require.Zero(t, tokens.stored.Load())

	service.err = nil
	require.NoError(t, noEvents())
	require.EqualValues(t, 1, tokens.stored.Load(), "the wallet is told about tokens stored from events")
}

type countingTokensService struct {
	CommunityTokensServiceInterface
	calls int
	err   error
}

func (s *countingTokensService) GetAssetContractData(context.Context, uint64, string) (*AssetContractData, error) {
	s.calls++
	return &AssetContractData{}, s.err
}

func (s *countingTokensService) GetCollectibleContractData(context.Context, uint64, string) (*CollectibleContractData, error) {
	s.calls++
	return &CollectibleContractData{}, s.err
}

func TestStartReadsContractsOfFollowedCommunitiesOnly(t *testing.T) {
	delay := restoreCommunityTokensDelay
	restoreCommunityTokensDelay = 0
	t.Cleanup(func() { restoreCommunityTokensDelay = delay })
	tokens := &testTokenManager{registered: make(chan registeredAssets, 10)}
	service := &countingTokensService{}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens), WithCommunityTokensService(service))
	community.config.Joined = false
	community.config.Spectated = false
	storeListedTokens(t, m, community)

	m.restoreCommunityTokens()

	require.Equal(t, community.IDString(), awaitShutdownResult(t, tokens.registered).communityID)
	require.Zero(t, service.calls)
}

// Without a token owner only the key of the community itself may sign for it.
func TestAssetsOfAnImpersonatedCommunityAreNotRegistered(t *testing.T) {
	tokens := &testTokenManager{registered: make(chan registeredAssets, 10)}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens))
	require.True(t, community.SignedByOwner())

	impostor, err := crypto.GenerateKey()
	require.NoError(t, err)
	community.setControlNode(&impostor.PublicKey)
	require.False(t, community.SignedByOwner())
	m.registerCommunityAssets(community, listedMetadata)
	require.Empty(t, tokens.registered)
}

func TestRegisteredAssetsOfOtherCommunitiesAreLimited(t *testing.T) {
	tokens := &testTokenManager{registered: make(chan registeredAssets, 10)}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens))
	var metadata []*protobuf.CommunityTokenMetadata
	for i := 1; i <= 2*maxUnfollowedAssets; i++ {
		metadata = append(metadata, &protobuf.CommunityTokenMetadata{ContractAddresses: map[uint64]string{readableChain: gethcommon.BigToAddress(big.NewInt(int64(i))).Hex()}})
	}
	for _, joined := range []bool{true, false} {
		community.config.Joined = joined
		m.registerCommunityAssets(community, metadata)
		want := map[bool]int{true: len(metadata), false: maxUnfollowedAssets}[joined]
		require.Len(t, awaitShutdownResult(t, tokens.registered).assets, want)
	}
}
