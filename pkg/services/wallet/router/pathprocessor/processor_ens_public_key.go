package pathprocessor

import (
	"context"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	ethTypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/status-im/status-go/internal/contracts"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/internal/transactions"
	"github.com/status-im/status-go/pkg/services/ens/ensresolver"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
	pathProcessorCommon "github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor/common"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

// ENSPublicKeyProcessor links an ENS name to a chat key: it writes the name's
// chat key records, in the form its resolver takes.
type ENSPublicKeyProcessor struct {
	contractMaker   *contracts.ContractMaker
	ethClientGetter rpc.EthClientGetter
	transactor      transactions.TransactorIface
	ensResolver     ensResolverIface
}

func NewENSPublicKeyProcessor(ethClientGetter rpc.EthClientGetter, transactor transactions.TransactorIface, ensResolver *ensresolver.EnsResolver) *ENSPublicKeyProcessor {
	return &ENSPublicKeyProcessor{
		contractMaker:   contracts.NewContractMaker(ethClientGetter),
		ethClientGetter: ethClientGetter,
		transactor:      transactor,
		ensResolver:     ensResolver,
	}
}

func createENSPublicKeyErrorResponse(err error) error {
	return createErrorResponse(pathProcessorCommon.ProcessorENSPublicKeyName, err)
}

func (s *ENSPublicKeyProcessor) Name() string {
	return pathProcessorCommon.ProcessorENSPublicKeyName
}

func (s *ENSPublicKeyProcessor) AvailableFor(params ProcessorInputParams) (bool, error) {
	return params.FromChain.ChainID == walletCommon.EthereumMainnet ||
		params.FromChain.ChainID == walletCommon.EthereumSepolia ||
		params.FromChain.ChainID == walletCommon.AnvilMainnet, nil
}

func (s *ENSPublicKeyProcessor) CalculateFees(params ProcessorInputParams) (*big.Int, *big.Int, error) {
	return walletCommon.ZeroBigIntValue(), walletCommon.ZeroBigIntValue(), nil
}

// ensLookupTimeout bounds the chain reads that find where a name's chat key is written.
const ensLookupTimeout = 30 * time.Second

func (s *ENSPublicKeyProcessor) PackTxInputData(params ProcessorInputParams) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ensLookupTimeout)
	defer cancel()
	target, err := s.ensResolver.LinkTarget(ctx, params.FromChain.ChainID, params.Username)
	if err != nil {
		return []byte{}, createENSPublicKeyErrorResponse(err)
	}

	data, err := ensresolver.LinkCalldata(target, params.Username, params.PublicKey)
	if err != nil {
		return []byte{}, createENSPublicKeyErrorResponse(err)
	}
	return data, nil
}

func (s *ENSPublicKeyProcessor) EstimateGas(params ProcessorInputParams, input []byte) (uint64, error) {
	contractAddress, err := s.GetContractAddress(params)
	if err != nil {
		return 0, createENSPublicKeyErrorResponse(err)
	}

	ethClient, err := s.ethClientGetter.EthClient(params.FromChain.ChainID)
	if err != nil {
		return 0, err
	}

	msg := ethereum.CallMsg{
		From:  params.FromAddr,
		To:    &contractAddress,
		Value: walletCommon.ZeroBigIntValue(),
		Data:  input,
	}

	estimation, err := ethClient.EstimateGas(context.Background(), msg)
	if err != nil {
		return 0, createENSPublicKeyErrorResponse(err)
	}

	return estimation, nil
}

func (s *ENSPublicKeyProcessor) BuildTransactionV2(sendArgs *wallettypes.SendTxArgs, lastUsedNonce int64) (*ethTypes.Transaction, uint64, error) {
	return s.transactor.ValidateAndBuildTransaction(sendArgs.FromChainID, *sendArgs, lastUsedNonce)
}

func (s *ENSPublicKeyProcessor) CalculateAmountOut(params ProcessorInputParams) (*big.Int, error) {
	return params.AmountIn, nil
}

func (s *ENSPublicKeyProcessor) GetContractAddress(params ProcessorInputParams) (common.Address, error) {
	ctx, cancel := context.WithTimeout(context.Background(), ensLookupTimeout)
	defer cancel()
	addr, err := s.ensResolver.Resolver(ctx, params.FromChain.ChainID, params.Username)
	if err != nil {
		return common.Address{}, createENSPublicKeyErrorResponse(err)
	}
	if *addr == walletCommon.ZeroAddress() {
		return common.Address{}, ErrENSResolverNotFound
	}
	return *addr, nil
}
