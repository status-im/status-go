package communities

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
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
	calls  int
	err    error
	onCall func()
}

func (s *countingTokensService) GetAssetContractData(context.Context, uint64, string) (*AssetContractData, error) {
	s.calls++
	if s.onCall != nil {
		s.onCall()
	}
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

// Only the key of a community, or its verified token owner, may list its tokens.
func TestImpersonatedCommunityListsNoAssets(t *testing.T) {
	for name, secondClock := range map[string]uint64{"same clock": 1, "next clock": 2} {
		t.Run(name, func(t *testing.T) {
			tokens := &testTokenManager{registered: make(chan registeredAssets, 10)}
			service := &countingTokensService{}
			m, _ := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens), WithCommunityTokensService(service))
			impersonated, err := crypto.GenerateKey()
			require.NoError(t, err)
			impostor, err := crypto.GenerateKey()
			require.NoError(t, err)
			communityID := cryptotypes.EncodeHex(crypto.CompressPubkey(&impersonated.PublicKey))
			handle := func(clock uint64, permissions map[string]*protobuf.CommunityTokenPermission) (*CommunityResponse, error) {
				description := &protobuf.CommunityDescription{
					ID: communityID, Clock: clock, CommunityTokensMetadata: listedMetadata, TokenPermissions: permissions,
					Permissions: &protobuf.CommunityPermissions{Access: protobuf.CommunityPermissions_AUTO_ACCEPT},
					Identity:    &protobuf.ChatIdentity{DisplayName: "fake", Description: "fake"},
				}
				payload, err := proto.Marshal(description)
				require.NoError(t, err)
				return m.HandleCommunityDescriptionMessage(&impostor.PublicKey, description, payload, nil)
			}

			response, err := handle(1, nil)
			require.NoError(t, err)
			require.False(t, response.Community.SignedByOwner())
			require.Equal(t, []string{communityID}, tokens.hidden)

			_, err = handle(secondClock, map[string]*protobuf.CommunityTokenPermission{"owner": {
				Id: "owner", Type: protobuf.CommunityTokenPermission_BECOME_TOKEN_OWNER,
				TokenCriteria: []*protobuf.TokenCriteria{{
					Type: protobuf.CommunityTokenType_ERC721, ContractAddresses: map[uint64]string{readableChain: assetAddress}, AmountInWei: "1",
				}},
			}})
			require.NoError(t, err)
			stored, err := m.GetByIDString(communityID)
			require.NoError(t, err)
			require.False(t, stored.SignedByOwner())
			awaiting, err := m.IsAwaitingValidation(stored.ID())
			require.NoError(t, err)
			require.True(t, awaiting, "the owner is to be verified")

			require.NoError(t, m.Stop())
			require.Empty(t, tokens.registered)
			require.Zero(t, service.calls)
			require.Zero(t, tokens.stored.Load())
		})
	}
}

func TestTokensOfUnfollowedCommunityAreReadSparingly(t *testing.T) {
	var metadata []*protobuf.CommunityTokenMetadata
	for i := 1; i <= 2*maxUnfollowedTokens; i++ {
		metadata = append(metadata, &protobuf.CommunityTokenMetadata{
			Name: "T", Symbol: fmt.Sprint("T", i), TokenType: protobuf.CommunityTokenType_ERC20,
			ContractAddresses: map[uint64]string{readableChain: gethcommon.BigToAddress(big.NewInt(int64(i))).Hex()},
		})
	}
	for name, tc := range map[string]struct {
		followed bool
		err      error
		reads    int
	}{
		"followed":                    {followed: true, reads: len(metadata)},
		"followed, unreachable":       {followed: true, err: errors.New("no RPC provider"), reads: len(metadata)},
		"not followed":                {reads: maxUnfollowedTokens},
		"not followed, not reachable": {err: errors.New("no RPC provider"), reads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			service := &countingTokensService{err: tc.err}
			m, community := newShutdownTestManager(t, nil, nil, WithCommunityTokensService(service))
			community.config.Joined, community.config.Spectated = tc.followed, false
			community.config.CommunityDescription.CommunityTokensMetadata = metadata

			_, err := m.handleCommunityTokensMetadata(community, false)
			require.Equal(t, tc.err != nil, err != nil)
			require.Equal(t, tc.reads, service.calls)
		})
	}
}

// Tokens can be stored by two descriptions or events at once.
func TestTokenStoredMeanwhileIsNoFailure(t *testing.T) {
	service := &countingTokensService{}
	m, community := newShutdownTestManager(t, nil, nil, WithCommunityTokensService(service))
	require.NoError(t, m.SaveCommunity(community))
	service.onCall = func() {
		service.onCall = nil
		stored, err := m.storeCommunityToken(community, listedMetadata[0], readableChain, assetAddress)
		require.NoError(t, err)
		require.True(t, stored)
	}
	stored, err := m.storeCommunityToken(community, listedMetadata[0], readableChain, assetAddress)
	require.NoError(t, err)
	require.False(t, stored)
}

func TestStartRegistersAllCommunitiesBeforeReadingContracts(t *testing.T) {
	delay := restoreCommunityTokensDelay
	restoreCommunityTokensDelay = 0
	t.Cleanup(func() { restoreCommunityTokensDelay = delay })
	tokens := &testTokenManager{registered: make(chan registeredAssets, 10)}
	registeredAtFirstRead := -1
	service := &countingTokensService{}
	service.onCall = func() {
		if registeredAtFirstRead < 0 {
			registeredAtFirstRead = len(tokens.registered)
		}
	}
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(tokens), WithCommunityTokensService(service))
	storeListedTokens(t, m, community)
	second, err := m.CreateCommunity(&requests.CreateCommunity{Name: "second", Description: "second", Membership: protobuf.CommunityPermissions_AUTO_ACCEPT}, true)
	require.NoError(t, err)
	storeListedTokens(t, m, second)

	m.restoreCommunityTokens()

	require.Equal(t, 2, registeredAtFirstRead)
}
