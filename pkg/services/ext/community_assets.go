package ext

import (
	"errors"
	"fmt"

	"github.com/status-im/status-go/internal/protocol"
	"github.com/status-im/status-go/internal/protocol/communities"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

var errOwnerNotVerified = errors.New("community owner is not verified yet")

type communityAssetsSource interface {
	FindCommunityInfoFromDB(communityID string) (*communities.Community, error)
	FetchCommunity(request *protocol.FetchCommunityRequest) (*communities.Community, error)
	IsCommunityAwaitingValidation(communityID string) (bool, error)
	Online() bool
}

// StoredCommunityAssets returns the tokens listed in the stored
// description, and whether there is one.
func (s *Service) StoredCommunityAssets(communityID string) ([]tokentypes.CommunityAsset, bool, error) {
	messenger, err := s.messengerOrErr()
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", tokentypes.ErrCommunityLookupUnavailable, err)
	}
	return storedCommunityAssets(messenger, communityID)
}

// FetchCommunityAssets returns the tokens listed in the latest description
// store nodes have, and whether there is one. It returns an error when the
// lookup could not be completed.
func (s *Service) FetchCommunityAssets(communityID string) ([]tokentypes.CommunityAsset, bool, error) {
	messenger, err := s.messengerOrErr()
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", tokentypes.ErrCommunityLookupUnavailable, err)
	}
	return fetchCommunityAssets(messenger, communityID)
}

func storedCommunityAssets(source communityAssetsSource, communityID string) ([]tokentypes.CommunityAsset, bool, error) {
	community, err := source.FindCommunityInfoFromDB(communityID)
	if errors.Is(err, communities.ErrOrgNotFound) {
		return nil, false, nil
	}
	if err != nil || community == nil {
		return nil, false, err
	}
	return listedByOwner(community)
}

func listedByOwner(community *communities.Community) ([]tokentypes.CommunityAsset, bool, error) {
	if !community.SignedByOwner() {
		return nil, false, errOwnerNotVerified
	}
	return communities.ListedAssets(community.CommunityTokensMetadata()), true, nil
}

func fetchCommunityAssets(source communityAssetsSource, communityID string) ([]tokentypes.CommunityAsset, bool, error) {
	community, err := source.FetchCommunity(&protocol.FetchCommunityRequest{
		CommunityKey:    communityID,
		WaitForResponse: true,
	})
	if err != nil && (errors.Is(err, protocol.ErrStoreNodesNotAllowed) || !source.Online()) {
		return nil, false, fmt.Errorf("%w: %w", tokentypes.ErrCommunityLookupUnavailable, err)
	}
	if err != nil {
		return nil, false, err
	}
	if community != nil {
		return listedByOwner(community)
	}

	// Store nodes have nothing newer than the stored description, or nothing at all.
	listed, found, err := storedCommunityAssets(source, communityID)
	if err != nil || found {
		return listed, found, err
	}
	awaiting, err := source.IsCommunityAwaitingValidation(communityID)
	if err != nil {
		return nil, false, err
	}
	if awaiting {
		return nil, false, errOwnerNotVerified
	}
	return nil, false, nil
}
