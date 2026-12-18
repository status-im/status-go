package alchemy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/rpc/chain/ethclient"
)

// fakeBalancesClient serves pages of token balances, one per page key.
type fakeBalancesClient struct {
	ethclient.EthClientInterface
	pages  map[string]string
	err    error
	failAt string
	method string
	calls  int
}

func (c *fakeBalancesClient) EthClient(uint64) (ethclient.EthClientInterface, error) {
	return c, nil
}

func (c *fakeBalancesClient) CallContext(_ context.Context, result interface{}, method string, args ...interface{}) error {
	c.method = method
	c.calls++
	if c.err != nil {
		return c.err
	}
	options := args[2].(tokenBalancesOptions)
	if c.failAt != "" && options.PageKey == c.failAt {
		return errors.New("offline")
	}
	return json.Unmarshal([]byte(c.pages[options.PageKey]), result)
}

func TestFetchHeldTokens(t *testing.T) {
	held, sentAway, failed, next := common.Address{0xa}, common.Address{0xb}, common.Address{0xc}, common.Address{0xd}
	client := &fakeBalancesClient{pages: map[string]string{
		"": `{"pageKey":"2","tokenBalances":[
			{"contractAddress":"` + held.Hex() + `","tokenBalance":"0x0000000000000000000000000000000000000000000000000000000000000005"},
			{"contractAddress":"` + sentAway.Hex() + `","tokenBalance":"0x0000000000000000000000000000000000000000000000000000000000000000"},
			{"contractAddress":"` + failed.Hex() + `","tokenBalance":null,"error":"failed"}]}`,
		"2": `{"tokenBalances":[{"contractAddress":"` + next.Hex() + `","tokenBalance":"0x1"}]}`,
	}}

	contracts, err := NewClient(client).FetchHeldTokens(context.Background(), 1, common.Address{0x1})
	require.NoError(t, err)
	require.Equal(t, []common.Address{held, failed, next}, contracts)
	require.Equal(t, getTokenBalancesMethod, client.method)

	client.failAt = "2"
	contracts, err = NewClient(client).FetchHeldTokens(context.Background(), 1, common.Address{0x1})
	require.Error(t, err)
	require.Equal(t, []common.Address{held, failed}, contracts)

	client.err = errors.New("offline")
	_, err = NewClient(client).FetchHeldTokens(context.Background(), 1, common.Address{0x1})
	require.Error(t, err)
}

func TestFetchHeldTokensReadsAtMostMaxPages(t *testing.T) {
	client := &fakeBalancesClient{pages: make(map[string]string)}
	for page := 0; page <= maxTokenBalancesPages; page++ {
		key := ""
		if page > 0 {
			key = fmt.Sprint(page)
		}
		client.pages[key] = fmt.Sprintf(`{"pageKey":"%d","tokenBalances":[{"contractAddress":"%s","tokenBalance":"0x1"}]}`, page+1, common.BigToAddress(common.Big1).Hex())
	}
	contracts, err := NewClient(client).FetchHeldTokens(context.Background(), 1, common.Address{0x1})
	require.NoError(t, err)
	require.Len(t, contracts, maxTokenBalancesPages)
	require.Equal(t, maxTokenBalancesPages, client.calls)
}
