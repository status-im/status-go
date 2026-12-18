package communityassets

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"

	w_common "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
)

type erc20Holdings interface {
	FetchHeldTokens(ctx context.Context, chainID uint64, account common.Address) ([]common.Address, error)
}

type erc721Holdings interface {
	OwnedContracts(chainID w_common.ChainID, owner common.Address) ([]common.Address, error)
}

// HeldTokens asks Alchemy for the ERC20 tokens an account holds. The ERC721 ones
// are those the collectibles service stores.
type HeldTokens struct {
	ERC20  erc20Holdings
	ERC721 erc721Holdings
}

// HeldTokenContracts returns the tokens it could read, also when it returns an error.
func (h HeldTokens) HeldTokenContracts(ctx context.Context, chainID uint64, account common.Address) ([]common.Address, error) {
	held, erc20Err := h.ERC20.FetchHeldTokens(ctx, chainID, account)
	if errors.Is(erc20Err, thirdparty.ErrChainIDNotSupported) {
		erc20Err = nil
	}
	owned, erc721Err := h.ERC721.OwnedContracts(w_common.ChainID(chainID), account)
	return append(held, owned...), errors.Join(erc20Err, erc721Err)
}
