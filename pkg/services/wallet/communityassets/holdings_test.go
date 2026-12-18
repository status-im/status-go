package communityassets

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	w_common "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
)

type fakeERC20 struct {
	held []common.Address
	err  error
}

func (f fakeERC20) FetchHeldTokens(context.Context, uint64, common.Address) ([]common.Address, error) {
	return f.held, f.err
}

type fakeERC721 []common.Address

func (f fakeERC721) OwnedContracts(w_common.ChainID, common.Address) ([]common.Address, error) {
	return f, nil
}

func TestHeldTokensOfBothStandards(t *testing.T) {
	erc20, erc721 := common.Address{0xa}, common.Address{0xb}
	held, err := HeldTokens{ERC20: fakeERC20{held: []common.Address{erc20}}, ERC721: fakeERC721{erc721}}.HeldTokenContracts(context.Background(), chain, account)
	require.NoError(t, err)
	require.Equal(t, []common.Address{erc20, erc721}, held)

	held, err = HeldTokens{ERC20: fakeERC20{err: thirdparty.ErrChainIDNotSupported}, ERC721: fakeERC721{erc721}}.HeldTokenContracts(context.Background(), chain, account)
	require.NoError(t, err)
	require.Equal(t, []common.Address{erc721}, held)

	held, err = HeldTokens{ERC20: fakeERC20{err: errOffline}, ERC721: fakeERC721{erc721}}.HeldTokenContracts(context.Background(), chain, account)
	require.ErrorIs(t, err, errOffline)
	require.Equal(t, []common.Address{erc721}, held)
}
