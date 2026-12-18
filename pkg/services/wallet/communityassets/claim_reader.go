package communityassets

import (
	"context"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/contracts/community-tokens/assets"
	"github.com/status-im/status-go/internal/healthmanager/provider_errors"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/pkg/services/wallet/token"
)

const (
	baseTokenURIMethod = "baseTokenURI"
	// maxURIOutput is far above the size of an encoded community ID.
	maxURIOutput = 1024
)

// ContractClaimReader reads the baseTokenURI of contracts, where the community
// tokens name their community.
type ContractClaimReader struct {
	clients rpc.EthClientGetter
}

func NewContractClaimReader(clients rpc.EthClientGetter) *ContractClaimReader {
	return &ContractClaimReader{clients: clients}
}

// CommunityOf returns an error only when the contract gave no answer. A contract
// without a baseTokenURI names no community.
func (r *ContractClaimReader) CommunityOf(ctx context.Context, chainID uint64, contract common.Address) (string, error) {
	client, err := r.clients.EthClient(chainID)
	if err != nil {
		return "", err
	}
	contractABI, err := assets.AssetsMetaData.GetAbi()
	if err != nil {
		return "", err
	}
	input, err := contractABI.Pack(baseTokenURIMethod)
	if err != nil {
		return "", err
	}
	output, err := client.CallContract(ctx, ethereum.CallMsg{To: &contract, Data: input}, nil)
	if provider_errors.IsRevertError(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if len(output) == 0 {
		code, err := client.CodeAt(ctx, contract, nil)
		if err != nil {
			return "", err
		}
		if len(code) == 0 {
			// The node may be behind the one that reported the transfer.
			return "", bind.ErrNoCode
		}
	}
	if len(output) > maxURIOutput {
		return "", nil
	}
	var uri string
	if err := contractABI.UnpackIntoInterface(&uri, baseTokenURIMethod, output); err != nil {
		return "", nil
	}
	return token.CommunityIDFromTokenURI(uri), nil
}
