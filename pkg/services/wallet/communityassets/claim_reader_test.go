package communityassets

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	communityabi "github.com/status-im/status-go/internal/contracts/community-tokens/assets"
	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/rpc/chain/ethclient"
	"github.com/status-im/status-go/pkg/services/utils"
)

type fakeEthClient struct {
	ethclient.EthClientInterface
	output []byte
	err    error
	code   []byte
}

func (c fakeEthClient) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return c.code, nil
}

func (c fakeEthClient) EthClient(uint64) (ethclient.EthClientInterface, error) { return c, nil }

func (c fakeEthClient) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return c.output, c.err
}

type revertError struct{}

func (revertError) Error() string  { return "call failed" }
func (revertError) ErrorCode() int { return 3 }

func TestCommunityOf(t *testing.T) {
	contractABI, err := communityabi.AssetsMetaData.GetAbi()
	require.NoError(t, err)
	answer := func(uri string) []byte {
		output, err := contractABI.Methods["baseTokenURI"].Outputs.Pack(uri)
		require.NoError(t, err)
		return output
	}
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	id := cryptotypes.HexBytes(crypto.CompressPubkey(&key.PublicKey))
	compressed, err := utils.SerializePublicKey(id)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		client fakeEthClient
		want   string
		fails  bool
	}{
		"community token":               {client: fakeEthClient{output: answer(compressed + "/")}, want: cryptotypes.EncodeHex(id)},
		"other URI":                     {client: fakeEthClient{output: answer("ipfs://something/")}},
		"empty URI":                     {client: fakeEthClient{output: answer("")}},
		"very long URI":                 {client: fakeEthClient{output: answer(strings.Repeat("z", 1<<20))}},
		"not a string":                  {client: fakeEthClient{output: []byte{1}}},
		"not deployed on the node yet":  {client: fakeEthClient{}, fails: true},
		"answers anything with nothing": {client: fakeEthClient{code: []byte{1}}},
		"reverted":                      {client: fakeEthClient{err: errors.New("execution reverted")}},
		"reverted by code":              {client: fakeEthClient{err: revertError{}}},
		"provider unreachable":          {client: fakeEthClient{err: errors.New("connection refused")}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			communityID, err := NewContractClaimReader(tc.client).CommunityOf(context.Background(), 1, common.Address{0xa})
			require.Equal(t, tc.fails, err != nil)
			require.Equal(t, tc.want, communityID)
		})
	}
}
