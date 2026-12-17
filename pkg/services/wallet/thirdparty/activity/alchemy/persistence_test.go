package alchemy_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/db/walletdb"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty/activity/alchemy"
)

var jsonTransfers = `[{
    "asset": "ETH",
    "blockNum": "0x15f3d0f",
    "category": "external",
    "from": "0xe0798e0070d223bed269267bba11f4abffe27a77",
    "hash": "0x90881ea417474e643fbd9c533f10a2277b6e52e99c218bd933baba7929fd1afa",
    "metadata": {
        "blockTimestamp": "2025-07-28T16:14:59Z"
    },
    "rawContract": {
        "address": null,
        "decimal": "0x12",
        "value": "0x38d7ea4c68000"
    },
    "to": "0x0439e60f02a8900a951603950d8d4527f400c3f1",
    "tokenId": null,
    "uniqueId": "0x90881ea417474e643fbd9c533f10a2277b6e52e99c218bd933baba7929fd1afa:external",
    "value": 0.001
},
{
    "asset": "SNT",
    "blockNum": "0x157584e",
    "category": "erc20",
    "from": "0xf045fdc06d443e61fdfcec721b93d31d365c5a36",
    "hash": "0x655f6d479253fc2c64f4f7d6e936d34c27c6f513bd26fd7501ff3d3127db6ca0",
    "metadata": {
        "blockTimestamp": "2025-05-17T08:05:35Z"
    },
    "rawContract": {
        "address": "0x744d70fdbe2ba4cf95131626614a1763df805b9e",
        "decimal": "0x12",
        "value": "0x3635c9adc5dea00000"
    },
    "to": "0xe0798e0070d223bed269267bba11f4abffe27a77",
    "tokenId": null,
    "uniqueId": "0x655f6d479253fc2c64f4f7d6e936d34c27c6f513bd26fd7501ff3d3127db6ca0:log:545",
    "value": 1000
}]`

func TestSaveTransfers(t *testing.T) {

	var transfers []alchemy.Transfer

	err := json.Unmarshal([]byte(jsonTransfers), &transfers)
	if err != nil {
		log.Fatal("Failed to parse JSON:", err)
	}
	fmt.Println("transfer:", transfers[0])

	walletDB, err := testutils.SetupTestMemorySQLDB(walletdb.DbInitializer{})
	require.NoError(t, err)
	defer walletDB.Close()

	persistence := alchemy.NewPersistence(walletDB)
	address1 := common.HexToAddress("0xe0798e0070d223bed269267bba11f4abffe27a77")

	// Save the activity
	err = persistence.SaveTransfers(transfers, 1, address1)
	require.NoError(t, err)

	lastFetchedBlock, lastFetchedTimestamp, err := persistence.GetLastFetchedBlockAndTimestamp(context.Background(), 1, address1)

	require.NoError(t, err)
	require.NotNil(t, lastFetchedBlock)
	require.Equal(t, rpc.BlockNumber(23018767), *lastFetchedBlock)
	require.NotNil(t, lastFetchedTimestamp)

	// Test retrieving activities for specific addresses and chain IDs
	testCases := []struct {
		name      string
		chainIDs  []uint64
		addresses []common.Address
		limit     int
		expected  int // expected number of activities
	}{
		{
			name:      "fetch by address",
			chainIDs:  []uint64{1},
			addresses: []common.Address{address1},
			limit:     10,
			expected:  2,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			retrievedTransfers, err := persistence.GetHistory(context.Background(), tc.chainIDs, tc.addresses, allCategories, tc.limit, 0)
			require.NoError(t, err)
			require.Len(t, retrievedTransfers, tc.expected)

			if tc.expected > 0 {
				// Verify the content of retrieved activities
				for _, entry := range retrievedTransfers {
					require.NotEmpty(t, entry.Transfer.Hash)
					require.NotNil(t, entry.Transfer.BlockNum)
				}
			}
		})
	}
}

func TestStoredTokenContracts(t *testing.T) {
	var transfers []alchemy.Transfer
	require.NoError(t, json.Unmarshal([]byte(jsonTransfers), &transfers))
	walletDB, err := testutils.SetupTestMemorySQLDB(walletdb.DbInitializer{})
	require.NoError(t, err)
	defer walletDB.Close()
	p := alchemy.NewPersistence(walletDB)
	account := common.Address{0x1}
	collectible := common.HexToAddress("0x21f6f5cb75e81e5104d890d750270ed6538c50cb")
	received := transfers[1]
	received.Category = alchemy.TransferCategoryErc721
	received.RawContract.Address = &collectible
	require.NoError(t, p.SaveTransfers(append(transfers, transfers[0], transfers[1], received), 1, account))

	contracts, err := p.StoredTokenContracts(context.Background())
	require.NoError(t, err)
	require.Len(t, contracts, 1)
	require.ElementsMatch(t, []common.Address{common.HexToAddress("0x744d70fdbe2ba4cf95131626614a1763df805b9e"), collectible}, contracts[1])

	count, err := p.StoredTransferCount(context.Background(), 1, account)
	require.NoError(t, err)
	require.Equal(t, 5, count)
	count, err = p.StoredTransferCount(context.Background(), 10, account)
	require.NoError(t, err)
	require.Zero(t, count)
}
