package pathprocessor

//go:generate go tool mockgen -package=mock_pathprocessor -source=processor.go -destination=mock/processor.go

import (
	"context"
	"math/big"

	ethTypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/ens/ensresolver"
	"github.com/status-im/status-go/pkg/services/wallet/requests"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

type PathProcessor interface {
	// Name returns the name of the bridge
	Name() string
	// AvailableFor checks if the bridge is available for the given networks/tokens
	AvailableFor(params ProcessorInputParams) (bool, error)
	// CalculateFees calculates the fees for the bridge and returns the amount BonderFee and TokenFee (used for bridges)
	CalculateFees(params ProcessorInputParams) (*big.Int, *big.Int, error)
	// PackTxInputData packs tx for sending
	PackTxInputData(params ProcessorInputParams) ([]byte, error)
	// EstimateGas returns the raw node estimate; the router applies the buffer (BufferedGasEstimate)
	EstimateGas(params ProcessorInputParams, input []byte) (uint64, error)
	// CalculateAmountOut calculates the amount out
	CalculateAmountOut(params ProcessorInputParams) (*big.Int, error)
	// GetContractAddress returns the contract address
	GetContractAddress(params ProcessorInputParams) (common.Address, error)
	// BuildTransactionV2 builds the transaction based on SendTxArgs, returns the transaction and the used nonce (lastUsedNonce is -1 if it's the first tx)
	BuildTransactionV2(sendArgs *wallettypes.SendTxArgs, lastUsedNonce int64) (*ethTypes.Transaction, uint64, error)
}

type PathProcessorClearable interface {
	// Clear clears the local cache
	Clear()
}

// ApprovalPendingGasEstimator is implemented by processors that can name a gas limit
// for the main tx while it cannot be simulated yet because the approval it needs is
// not mined. The router asks for it only once the allowance is known to be too low.
type ApprovalPendingGasEstimator interface {
	// GasBeforeApproval returns the gas limit to show until the approval is mined,
	// and whether the processor has one.
	GasBeforeApproval(params ProcessorInputParams) (uint64, bool)
}

// ensResolverIface is the subset of ensresolver.EnsResolver used by the ENS processors,
// so tests can substitute a fake.
type ensResolverIface interface {
	GetRegistrarAddress(ctx context.Context, chainID uint64) (common.Address, error)
	Resolver(ctx context.Context, chainID uint64, username string) (*common.Address, error)
	LinkTarget(ctx context.Context, chainID uint64, username string) (*ensresolver.LinkTarget, error)
}

type ProcessorInputParams struct {
	FromChain *params.Network
	ToChain   *params.Network
	FromAddr  common.Address
	ToAddr    common.Address
	FromToken *tokentypes.Token
	ToToken   *tokentypes.Token
	AmountIn  *big.Int
	AmountOut *big.Int

	// extra params
	BonderFee          *big.Int
	Username           string
	PublicKey          string
	PackID             *big.Int
	SlippagePercentage float32
	RouteOrder         string

	// community related params
	CommunityParams *requests.CommunityRouteInputParams
}
