package tokentypes

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

// CommunityAsset is an ERC20 or ERC721 token as a community lists it in its signed description.
type CommunityAsset struct {
	ChainID  uint64
	Address  common.Address
	Name     string
	Symbol   string
	Decimals uint
}

// ErrCommunityLookupUnavailable tells that a community could not be looked up
// for a reason that has nothing to do with the community, as without a connection.
var ErrCommunityLookupUnavailable = errors.New("communities can't be looked up now")
