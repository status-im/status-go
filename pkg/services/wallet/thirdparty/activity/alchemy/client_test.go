package alchemy

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/rpc/chain/ethclient"
)

type fakeEthClient struct {
	ethclient.EthClientInterface
	response string
	err      error
	params   GetAssetTransfersParams
}

func (c *fakeEthClient) EthClient(uint64) (ethclient.EthClientInterface, error) {
	return c, nil
}

func (c *fakeEthClient) CallContext(_ context.Context, result interface{}, _ string, args ...interface{}) error {
	c.params = args[0].(GetAssetTransfersParams)
	if c.err != nil {
		return c.err
	}
	return json.Unmarshal([]byte(c.response), result)
}

func TestCursorRoundTrip(t *testing.T) {
	for _, want := range []struct {
		outgoing     string
		outgoingDone bool
		incoming     string
		incomingDone bool
	}{
		{"out-key", false, "in-key", false},
		{"", true, "in-key", false},
		{"out-key", false, "", true},
	} {
		outgoing, outgoingDone, incoming, incomingDone, err := decodeCursor(encodeCursor(want.outgoing, want.outgoingDone, want.incoming, want.incomingDone))
		require.NoError(t, err)
		require.Equal(t, want.outgoing, outgoing)
		require.Equal(t, want.outgoingDone, outgoingDone)
		require.Equal(t, want.incoming, incoming)
		require.Equal(t, want.incomingDone, incomingDone)
	}
	_, _, _, _, err := decodeCursor("broken")
	require.Error(t, err)
}

func TestFetchReceivedTokens(t *testing.T) {
	account := common.Address{0x1}
	tokenA, tokenB := common.Address{0xa}, common.Address{0xb}
	client := &fakeEthClient{response: `{"pageKey":"more","transfers":[
		{"category":"erc20","blockNum":"0x30","rawContract":{"address":"` + tokenA.Hex() + `"}},
		{"category":"erc721","blockNum":"0x20","rawContract":{"address":"` + tokenB.Hex() + `"}},
		{"category":"erc20","blockNum":"0x20","rawContract":{"address":"` + tokenA.Hex() + `"}}]}`}

	page, err := NewClient(client).FetchReceivedTokens(context.Background(), 1, account, 0x40)
	require.NoError(t, err)
	require.ElementsMatch(t, []common.Address{tokenA, tokenB}, page.Contracts)
	require.Equal(t, uint64(0x20), page.NextBlock)
	require.False(t, page.Last)
	require.Equal(t, account, *client.params.ToAddress)
	require.Nil(t, client.params.FromAddress)
	require.Equal(t, int64(0x40), client.params.ToBlock.Int64())
	require.Equal(t, []TransferCategory{TransferCategoryErc20, TransferCategoryErc721}, client.params.Category)
	require.Equal(t, TransferOrderNewToOld, client.params.Order)

	// A page within one block must not be asked for again.
	page, err = NewClient(client).FetchReceivedTokens(context.Background(), 1, account, 0x20)
	require.NoError(t, err)
	require.Equal(t, uint64(0x1f), page.NextBlock)

	client.response = `{"transfers":[]}`
	page, err = NewClient(client).FetchReceivedTokens(context.Background(), 1, account, 0)
	require.NoError(t, err)
	require.True(t, page.Last)
	require.Nil(t, client.params.ToBlock)

	client.err = errors.New("offline")
	_, err = NewClient(client).FetchReceivedTokens(context.Background(), 1, account, 0)
	require.Error(t, err)
}
