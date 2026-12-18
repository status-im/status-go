package communities

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/ens"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	v1 "github.com/status-im/status-go/internal/protocol/v1"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/internal/testutils"
	walletcommon "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

const shutdownTestTimeout = 2 * time.Second

type blockedCommunityRPC struct {
	started chan struct{}
	release chan struct{}
}

func newBlockedCommunityRPC(t *testing.T) blockedCommunityRPC {
	rpc := blockedCommunityRPC{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(rpc.release) })
	return rpc
}

func (r blockedCommunityRPC) wait(ctx context.Context) error {
	close(r.started)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.release:
		return errors.New("test released blocked RPC")
	}
}

type blockingCommunityTokens struct {
	CommunityTokensServiceInterface
	blockedCommunityRPC
}

func (s blockingCommunityTokens) GetAssetContractData(ctx context.Context, _ uint64, _ string) (*AssetContractData, error) {
	return &AssetContractData{}, s.finishMetadataLookup(ctx)
}

func (s blockingCommunityTokens) GetCollectibleContractData(ctx context.Context, _ uint64, _ string) (*CollectibleContractData, error) {
	return &CollectibleContractData{}, s.finishMetadataLookup(ctx)
}

func (s blockingCommunityTokens) finishMetadataLookup(ctx context.Context) error {
	err := s.wait(ctx)
	if errors.Is(err, context.Canceled) {
		// Exercise the persistence guard when a result arrives as shutdown begins.
		return nil
	}
	return err
}

func (s blockingCommunityTokens) FetchCollectibleOwnersByContractAddressDirectly(ctx context.Context, _ uint64, _ string) (*thirdparty.CollectibleContractOwnership, error) {
	return nil, s.wait(ctx)
}

type blockingOwnerVerifier struct{ blockedCommunityRPC }

func (v blockingOwnerVerifier) SafeGetSignerPubKey(ctx context.Context, _ uint64, _ string) (string, error) {
	return "", v.wait(ctx)
}

type blockingCollectibleOwners struct {
	CollectiblesManager
	blockedCommunityRPC
}

func (c blockingCollectibleOwners) FetchCollectibleOwnersByContractAddress(ctx context.Context, _ walletcommon.ChainID, _ gethcommon.Address) (*thirdparty.CollectibleContractOwnership, error) {
	return nil, c.wait(ctx)
}

type unavailableCollectibleOwners struct{ CollectiblesManager }

func (unavailableCollectibleOwners) FetchCollectibleOwnersByContractAddress(context.Context, walletcommon.ChainID, gethcommon.Address) (*thirdparty.CollectibleContractOwnership, error) {
	return nil, errors.New("ownership provider unavailable")
}

type blockingTokenBalances struct {
	TokenBalanceManager
	blockedCommunityRPC
}

type blockingTokenDiscovery struct{ blockedCommunityRPC }

func (b blockingTokenDiscovery) CommunityTokensStored() {}

func (b blockingTokenDiscovery) RegisterCommunityAssets(ctx context.Context, _ string, _ []tokentypes.CommunityAsset, _ bool) error {
	return b.wait(ctx)
}

func (b blockingTokenDiscovery) HideUnknownCommunityAssets(ctx context.Context, _ string) error {
	return b.wait(ctx)
}

func (b blockingTokenBalances) GetBalancesByChain(ctx context.Context, _ []gethcommon.Address, _ []*tokentypes.Token) (BalancesByChain, error) {
	return nil, b.wait(ctx)
}

func newShutdownTestManager(t *testing.T, owner OwnerVerifier, ensVerifier *ens.Verifier, opts ...ManagerOption) (*Manager, *Community) {
	t.Helper()
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, sqlite.Migrate(db))
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	m, err := NewManager(key, "", db, zap.NewNop(), ensVerifier, owner, nil, &TimeSourceStub{}, nil, nil, opts...)
	require.NoError(t, err)
	t.Cleanup(m.cancel)
	community, err := m.CreateCommunity(&requests.CreateCommunity{
		Name:        "shutdown",
		Description: "community for shutdown tests",
		Membership:  protobuf.CommunityPermissions_AUTO_ACCEPT,
	}, true)
	require.NoError(t, err)
	return m, community
}

func awaitShutdownResult[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(shutdownTestTimeout):
		t.Fatal("timed out waiting for shutdown test")
		var zero T
		return zero
	}
}

func requireManagerStops(t *testing.T, m *Manager, subscription <-chan *Subscription) {
	t.Helper()
	stopped := make(chan error, 1)
	go func() { stopped <- m.Stop() }()
	require.NoError(t, awaitShutdownResult(t, stopped))
	select {
	case event, ok := <-subscription:
		require.False(t, ok, "published after cancellation: %v", event)
	default:
		t.Fatal("subscription is still open")
	}
}

func TestManagerStopCancelsCommunityTokenMetadata(t *testing.T) {
	for _, tokenType := range []protobuf.CommunityTokenType{protobuf.CommunityTokenType_ERC20, protobuf.CommunityTokenType_ERC721} {
		t.Run(tokenType.String(), func(t *testing.T) {
			rpc := newBlockedCommunityRPC(t)
			m, community := newShutdownTestManager(t, nil, nil, WithCommunityTokensService(blockingCommunityTokens{blockedCommunityRPC: rpc}))
			const address = "0x0000000000000000000000000000000000000001"
			const chainID = 1
			_, err := community.AddCommunityTokensMetadata(&protobuf.CommunityTokenMetadata{
				TokenType: tokenType, ContractAddresses: map[uint64]string{chainID: address},
			})
			require.NoError(t, err)
			require.NoError(t, m.SaveCommunity(community))

			subscription := m.Subscribe()
			m.handleCommunityTokensMetadataAsync(community.IDString())
			awaitShutdownResult(t, rpc.started)
			requireManagerStops(t, m, subscription)
			exists, err := m.persistence.HasCommunityToken(community.IDString(), address, chainID)
			require.NoError(t, err)
			require.False(t, exists)
		})
	}
}

func TestManagerStopKeepsCancelledOwnerValidationQueued(t *testing.T) {
	rpc := newBlockedCommunityRPC(t)
	m, community := newShutdownTestManager(t, blockingOwnerVerifier{rpc}, nil)
	_, err := community.UpsertTokenPermission(&protobuf.CommunityTokenPermission{
		Id: "owner", Type: protobuf.CommunityTokenPermission_BECOME_TOKEN_OWNER,
		TokenCriteria: []*protobuf.TokenCriteria{{ContractAddresses: map[uint64]string{1: "0x1"}}},
	})
	require.NoError(t, err)

	payload, err := community.MarshaledDescription()
	require.NoError(t, err)
	payload, err = v1.WrapIntoAppLayerMessage(payload, protobuf.ApplicationMetadataMessage_COMMUNITY_DESCRIPTION, m.identity)
	require.NoError(t, err)
	awaiting, err := m.IsAwaitingValidation(community.ID())
	require.NoError(t, err)
	require.False(t, awaiting)
	require.NoError(t, m.Queue(&m.identity.PublicKey, community, community.Clock(), payload))
	awaiting, err = m.IsAwaitingValidation(community.ID())
	require.NoError(t, err)
	require.True(t, awaiting)

	subscription := m.Subscribe()
	result := make(chan error, 1)
	m.startWorker(func() {
		_, err := m.ValidateCommunityByID(community.ID())
		result <- err
	})
	awaitShutdownResult(t, rpc.started)
	requireManagerStops(t, m, subscription)
	require.ErrorIs(t, awaitShutdownResult(t, result), context.Canceled)

	queued, err := m.persistence.getCommunityToValidateByID(community.ID())
	require.NoError(t, err)
	require.Len(t, queued, 1)
}

func TestManagerStopDuringTokenDiscoveryKeepsArchiveClock(t *testing.T) {
	rpc := newBlockedCommunityRPC(t)
	m, community := newShutdownTestManager(t, nil, nil, WithTokenManager(blockingTokenDiscovery{rpc}))
	const archiveClock = uint64(1)
	require.NoError(t, m.persistence.SaveCommunityArchiveInfo(community.ID(), archiveClock, 0))

	prevClock := community.Clock()
	description := proto.CloneOf(community.Description())
	description.Clock++
	description.ArchiveLinkClock = archiveClock + 1
	description.CommunityTokensMetadata = []*protobuf.CommunityTokenMetadata{{
		TokenType:         protobuf.CommunityTokenType_ERC20,
		ContractAddresses: map[uint64]string{1: "0x0000000000000000000000000000000000000001"},
	}}

	subscription := m.Subscribe()
	result := make(chan error, 1)
	m.startWorker(func() {
		_, err := m.handleCommunityDescriptionMessageCommon(community, description, nil, nil)
		result <- err
	})
	awaitShutdownResult(t, rpc.started)
	requireManagerStops(t, m, subscription)
	require.ErrorIs(t, awaitShutdownResult(t, result), context.Canceled)

	saved, err := m.GetByID(community.ID())
	require.NoError(t, err)
	require.Equal(t, prevClock, saved.Clock())
	savedArchiveClock, err := m.persistence.GetArchiveLinkMessageClock(community.ID())
	require.NoError(t, err)
	require.Equal(t, archiveClock, savedArchiveClock)
}

func TestManagerStopCancelsMembershipReevaluation(t *testing.T) {
	for _, lookup := range []string{"collectible ownership", "direct collectible fallback", "channel ERC20 balance", "ENS name"} {
		t.Run(lookup, func(t *testing.T) {
			rpc := newBlockedCommunityRPC(t)
			const address = "0x0000000000000000000000000000000000000001"
			chainID := uint64(1)
			criteria := &protobuf.TokenCriteria{Type: protobuf.CommunityTokenType_ERC721, AmountInWei: "1"}
			permissionType := protobuf.CommunityTokenPermission_BECOME_MEMBER
			var verifier *ens.Verifier
			var options []ManagerOption
			var ensCancelled chan struct{}
			switch lookup {
			case "collectible ownership":
				options = append(options, WithCollectiblesManager(blockingCollectibleOwners{blockedCommunityRPC: rpc}))
			case "direct collectible fallback":
				chainID = walletcommon.AnvilMainnet
				options = append(options, WithCollectiblesManager(unavailableCollectibleOwners{}),
					WithCommunityTokensService(blockingCommunityTokens{blockedCommunityRPC: rpc}))
			case "channel ERC20 balance":
				criteria.Type = protobuf.CommunityTokenType_ERC20
				permissionType = protobuf.CommunityTokenPermission_CAN_VIEW_CHANNEL
				options = append(options, WithCollectiblesManager(&testCollectiblesManager{}),
					WithTokenBalanceManager(blockingTokenBalances{blockedCommunityRPC: rpc}))
			case "ENS name":
				criteria.Type = protobuf.CommunityTokenType_ENS
				criteria.EnsPattern = "*.eth"
				options = append(options, WithCollectiblesManager(&testCollectiblesManager{}),
					WithTokenBalanceManager(&testTokenBalanceManager{}))
				ensCancelled = make(chan struct{}, 1)
				release := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
					_, _ = io.Copy(io.Discard, req.Body)
					close(rpc.started)
					select {
					case <-req.Context().Done():
						ensCancelled <- struct{}{}
					case <-release:
					}
				}))
				t.Cleanup(server.Close)
				t.Cleanup(func() { close(release) })
				verifier = ens.New(zap.NewNop(), nil, nil, server.URL, "")
			}
			if criteria.Type != protobuf.CommunityTokenType_ENS {
				criteria.ContractAddresses = map[uint64]string{chainID: address}
			}

			m, community := newShutdownTestManager(t, nil, verifier, options...)
			member, err := crypto.GenerateKey()
			require.NoError(t, err)
			_, err = community.AddMember(&member.PublicKey, nil, community.Clock())
			require.NoError(t, err)
			_, err = community.UpsertTokenPermission(&protobuf.CommunityTokenPermission{
				Id: "permission", Type: permissionType, TokenCriteria: []*protobuf.TokenCriteria{criteria},
				ChatIds: []string{community.ChatID("channel")},
			})
			require.NoError(t, err)
			require.NoError(t, m.SaveCommunity(community))
			request := &RequestToJoin{
				PublicKey: crypto.PubkeyToHex(&member.PublicKey), Clock: 1,
				CommunityID: community.ID(), State: RequestToJoinStateAccepted,
			}
			request.CalculateID()
			require.NoError(t, m.SaveRequestToJoin(request))
			require.NoError(t, m.SaveRequestToJoinRevealedAddresses(request.ID, []*protobuf.RevealedAccount{{Address: address, ChainIds: []uint64{chainID}}}))

			statuses := make(chan signal.CommunityMemberReevaluationSignal, 2)
			signal.SetHandler(func(data []byte) {
				var envelope struct {
					Type  string
					Event signal.CommunityMemberReevaluationSignal
				}
				if json.Unmarshal(data, &envelope) == nil &&
					envelope.Type == signal.MemberReevaluationStatus &&
					envelope.Event.CommunityID == community.IDString() {
					statuses <- envelope.Event
				}
			})
			t.Cleanup(signal.ResetHandler)

			subscription := m.Subscribe()
			m.StartMembersReevaluationLoop(community.ID(), true)
			awaitShutdownResult(t, rpc.started)
			require.Equal(t, signal.CommunityMemberReevaluationSignal{
				CommunityID: community.IDString(), Status: signal.InProgress,
			}, awaitShutdownResult(t, statuses))
			requireManagerStops(t, m, subscription)
			require.Equal(t, signal.CommunityMemberReevaluationSignal{
				CommunityID: community.IDString(), Status: signal.Done,
			}, awaitShutdownResult(t, statuses))
			require.Empty(t, statuses)
			if ensCancelled != nil {
				awaitShutdownResult(t, ensCancelled)
			}
			saved, err := m.GetByID(community.ID())
			require.NoError(t, err)
			require.True(t, saved.HasMember(&member.PublicKey))
			require.Equal(t, community.Clock(), saved.Clock())
		})
	}
}

func TestManagerParentCancellationClosesWorkerAdmission(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	rpc := newBlockedCommunityRPC(t)
	m, _ := newShutdownTestManager(t, nil, nil, WithParentContext(parent))
	subscription := m.Subscribe()
	result := make(chan error, 1)
	m.startWorker(func() { result <- rpc.wait(m.ctx) })
	awaitShutdownResult(t, rpc.started)

	cancel()
	require.ErrorIs(t, awaitShutdownResult(t, result), context.Canceled)
	m.startWorker(func() { result <- nil })
	m.publish(&Subscription{})
	requireManagerStops(t, m, subscription)
	require.Empty(t, result)
	_, open := <-m.Subscribe()
	require.False(t, open)
}
