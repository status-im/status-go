package ext

import (
	"crypto/ecdsa"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/pausable"
	"github.com/status-im/status-go/internal/protocol"
	"github.com/status-im/status-go/internal/protocol/communities"
	communitiestoken "github.com/status-im/status-go/internal/protocol/communities/token"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

func TestServicePauseResumeBackgroundWithNilMessenger(t *testing.T) {
	svc := &Service{}
	require.NoError(t, svc.Pause())
	require.Equal(t, pausable.ServiceStatePaused, svc.PausableState())
	require.NoError(t, svc.Resume())
	require.Equal(t, pausable.ServiceStateRunning, svc.PausableState())
}

func TestServicePauseResumeBackgroundWithMessenger(t *testing.T) {
	svc := &Service{
		messenger: &protocol.Messenger{},
	}
	require.NoError(t, svc.Pause())
	require.Equal(t, pausable.ServiceStatePaused, svc.PausableState())
	require.NoError(t, svc.Resume())
	require.Equal(t, pausable.ServiceStateRunning, svc.PausableState())
}

// Regression test: right after a profile sync the community description
// (token metadata) can arrive before the community_tokens rows are synced,
// so the community token lookup legitimately returns nil. Filling metadata
// must tolerate that instead of crashing the node.
func TestFillCollectibleMetadataWithMissingCommunityToken(t *testing.T) {
	collectible := &thirdparty.FullCollectibleData{
		CollectibleData: thirdparty.CollectibleData{
			CommunityID: "0x0123",
		},
	}
	tokenMetadata := &protobuf.CommunityTokenMetadata{
		Name:        "Community Collectible",
		Description: "desc",
	}

	require.NotPanics(t, func() {
		fillCollectibleMetadata(collectible, nil, tokenMetadata, nil, nil)
	})

	require.Equal(t, "Community Collectible", collectible.CollectibleData.Name)
	require.False(t, collectible.CollectibleData.Soulbound)
	require.NotNil(t, collectible.CollectionData)
}

// Stands in for the messenger: the wallet's community info runs on its own goroutines,
// and a Stop (logout) can clear the service's messenger while it runs.
type fakeCommunityInfoSource struct {
	onFind  func()
	fetches int
}

func (f *fakeCommunityInfoSource) FindCommunityInfoFromDB(string) (*communities.Community, error) {
	if f.onFind != nil {
		f.onFind()
	}
	return nil, communities.ErrOrgNotFound
}

func (f *fakeCommunityInfoSource) FetchCommunity(*protocol.FetchCommunityRequest) (*communities.Community, error) {
	f.fetches++
	return nil, errors.New("messenger stopped")
}

func (f *fakeCommunityInfoSource) GetCommunityToken(string, int, string) (*communitiestoken.CommunityToken, error) {
	return nil, nil
}

// Regression test: a logout stopped the service between the community info lookup and
// the store node fetch, and the fetch then ran on a nil messenger (crash).
func TestCommunityInfoKeepsItsMessengerWhenTheServiceStops(t *testing.T) {
	svc := &Service{}
	source := &fakeCommunityInfoSource{onFind: func() { svc.setMessenger(nil) }}

	require.NotPanics(t, func() {
		_, err := fetchCommunityInfo(source, "0x0123")
		require.Error(t, err)
	})
	require.Equal(t, 1, source.fetches)

	require.NotPanics(t, func() {
		_, err := fetchCommunityInfoForCollectibles(source, "0x0123", nil)
		require.Error(t, err)
	})
	require.Equal(t, 2, source.fetches)
}

func TestCommunityInfoOfAStoppedServiceIsNotReady(t *testing.T) {
	svc := &Service{}

	_, err := svc.FetchCommunityInfo("0x0123")
	require.EqualError(t, err, "messenger not ready")

	_, err = svc.FillCollectiblesMetadata("0x0123", nil)
	require.EqualError(t, err, "messenger not ready")

	err = svc.FillCollectibleMetadata(nil, &thirdparty.FullCollectibleData{})
	require.EqualError(t, err, "messenger not ready")
}

func TestMessengerIsReadAndClearedSafelyAcrossGoroutines(t *testing.T) {
	svc := &Service{}
	messenger := &protocol.Messenger{}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				_ = svc.currentMessenger()
			}
		}()
	}
	for j := 0; j < 1000; j++ {
		svc.setMessenger(messenger)
		svc.setMessenger(nil)
	}
	wg.Wait()
	require.Nil(t, svc.currentMessenger())
}

func TestDeliveryLogFileIsBesideStatusGoLog(t *testing.T) {
	require.Equal(t, filepath.Join("/logs", "logos-delivery.log"), deliveryLogFile(params.NodeConfig{LogEnabled: true, LogDir: "/logs"}))
	require.Empty(t, deliveryLogFile(params.NodeConfig{LogEnabled: false, LogDir: "/logs"}))
	require.Empty(t, deliveryLogFile(params.NodeConfig{LogEnabled: true}))
}

type fakeCommunityAssetsSource struct {
	stored             *communities.Community
	storedAfterFetch   *communities.Community
	fetched            *communities.Community
	fetchErr           error
	awaitingValidation bool
	offline            bool
	didFetch           bool
}

func (f *fakeCommunityAssetsSource) FindCommunityInfoFromDB(string) (*communities.Community, error) {
	stored := f.stored
	if f.didFetch {
		stored = f.storedAfterFetch
	}
	if stored == nil {
		return nil, communities.ErrOrgNotFound
	}
	return stored, nil
}

func (f *fakeCommunityAssetsSource) FetchCommunity(*protocol.FetchCommunityRequest) (*communities.Community, error) {
	f.didFetch = true
	return f.fetched, f.fetchErr
}

func (f *fakeCommunityAssetsSource) Online() bool { return !f.offline }

func (f *fakeCommunityAssetsSource) IsCommunityAwaitingValidation(string) (bool, error) {
	return f.awaitingValidation, nil
}

type fixedTime struct{}

func (fixedTime) GetCurrentTime() uint64 { return 1 }

func communityListing(t *testing.T, name string) *communities.Community {
	return communityListingSignedBy(t, name, nil)
}

func communityListingSignedBy(t *testing.T, name string, controlNode *ecdsa.PublicKey) *communities.Community {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	community, err := communities.New(communities.Config{
		ID: &key.PublicKey, ControlNode: controlNode, MemberIdentity: key, Logger: zap.NewNop(),
		CommunityDescription: &protobuf.CommunityDescription{
			CommunityTokensMetadata: []*protobuf.CommunityTokenMetadata{{
				TokenType: protobuf.CommunityTokenType_ERC20, Name: name, ContractAddresses: map[uint64]string{1: "0x1"},
			}},
		},
	}, fixedTime{}, nil, nil)
	require.NoError(t, err)
	return community
}

func TestFetchCommunityAssets(t *testing.T) {
	community := communityListing(t, "Asset")
	impostor, err := crypto.GenerateKey()
	require.NoError(t, err)
	impersonated := communityListingSignedBy(t, "Fake", &impostor.PublicKey)
	for name, tc := range map[string]struct {
		source fakeCommunityAssetsSource
		found  bool
		fails  bool
	}{
		"fetched":                       {source: fakeCommunityAssetsSource{fetched: community}, found: true},
		"nothing newer than the stored": {source: fakeCommunityAssetsSource{storedAfterFetch: community}, found: true},
		"not found":                     {},
		"store nodes not asked":         {source: fakeCommunityAssetsSource{fetchErr: errors.New("not allowed")}, fails: true},
		"fetched from an impostor":      {source: fakeCommunityAssetsSource{fetched: impersonated}, fails: true},
		"stored from an impostor":       {source: fakeCommunityAssetsSource{storedAfterFetch: impersonated}, fails: true},
		"found, owner not verified yet": {source: fakeCommunityAssetsSource{awaitingValidation: true}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			listed, found, err := fetchCommunityAssets(&tc.source, "0x0123")
			require.Equal(t, tc.fails, err != nil)
			require.Equal(t, tc.found, found)
			if tc.found {
				require.Len(t, listed, 1)
				require.Equal(t, "Asset", listed[0].Name)
			}
		})
	}
}

func TestStoredCommunityAssets(t *testing.T) {
	listed, found, err := storedCommunityAssets(&fakeCommunityAssetsSource{stored: communityListing(t, "Asset")}, "0x0123")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, listed, 1)

	_, found, err = storedCommunityAssets(&fakeCommunityAssetsSource{}, "0x0123")
	require.NoError(t, err)
	require.False(t, found)

	_, _, err = (&Service{}).StoredCommunityAssets("0x0123")
	require.ErrorIs(t, err, tokentypes.ErrCommunityLookupUnavailable)
	_, _, err = (&Service{}).FetchCommunityAssets("0x0123")
	require.ErrorIs(t, err, tokentypes.ErrCommunityLookupUnavailable)
}

func TestCommunityLookupUnavailable(t *testing.T) {
	for name, tc := range map[string]struct {
		source      fakeCommunityAssetsSource
		unavailable bool
	}{
		"not allowed on this connection": {source: fakeCommunityAssetsSource{fetchErr: protocol.ErrStoreNodesNotAllowed}, unavailable: true},
		"offline":                        {source: fakeCommunityAssetsSource{fetchErr: errors.New("no store node"), offline: true}, unavailable: true},
		"store node failed":              {source: fakeCommunityAssetsSource{fetchErr: errors.New("timeout")}},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := fetchCommunityAssets(&tc.source, "0x0123")
			require.ErrorIs(t, err, tc.source.fetchErr)
			require.Equal(t, tc.unavailable, errors.Is(err, tokentypes.ErrCommunityLookupUnavailable))
		})
	}
}
