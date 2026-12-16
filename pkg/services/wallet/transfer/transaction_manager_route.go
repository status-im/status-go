package transfer

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"time"

	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethTypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/errors"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/transactions"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/requests"
	"github.com/status-im/status-go/pkg/services/wallet/responses"
	"github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor"
	pathProcessorCommon "github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor/common"
	"github.com/status-im/status-go/pkg/services/wallet/router/routes"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

func (tm *TransactionManager) ClearLocalRouterTransactionsData() {
	tm.routerTransactions = nil
}

func (tm *TransactionManager) ApprovalPlacedForPath(path *routes.Path) bool {
	return tm.SentApprovalNonceForPath(path) != nil
}

// SentApprovalNonceForPath returns nil if the path's approval isn't sent.
func (tm *TransactionManager) SentApprovalNonceForPath(path *routes.Path) *hexutil.Uint64 {
	for _, desc := range tm.routerTransactions {
		if desc.RouterPath.PathIdentity() == path.PathIdentity() && desc.IsApprovalPlaced() {
			nonce := hexutil.Uint64(desc.ApprovalTxData.Tx.Nonce())
			return &nonce
		}
	}
	return nil
}

// checkNonceFree refuses a suggested nonce that was taken since.
func (tm *TransactionManager) checkNonceFree(chainID uint64, from types.Address, nonce *hexutil.Uint64, chosenByUser bool) error {
	if nonce == nil || chosenByUser {
		return nil
	}
	free, err := tm.transactor.IsNonceFree(chainID, from, uint64(*nonce))
	if err != nil {
		return err
	}
	if !free {
		return ErrNonceTaken
	}
	return nil
}

func (tm *TransactionManager) anySwapPath(pred func(*wallettypes.RouterTransactionDetails) bool) bool {
	for _, desc := range tm.routerTransactions {
		if walletCommon.IsProcessorSwap(desc.RouterPath.ProcessorName) && pred(desc) {
			return true
		}
	}
	return false
}

func (tm *TransactionManager) ApprovalRequiredForSwap() bool {
	return tm.anySwapPath(func(desc *wallettypes.RouterTransactionDetails) bool { return desc.RouterPath.ApprovalRequired })
}

func (tm *TransactionManager) ApprovalPlacedForSwap() bool {
	return tm.anySwapPath(func(desc *wallettypes.RouterTransactionDetails) bool { return desc.IsApprovalPlaced() })
}

func (tm *TransactionManager) TxPlacedForSwap() bool {
	return tm.anySwapPath(func(desc *wallettypes.RouterTransactionDetails) bool { return desc.IsTxPlaced() })
}

func (tm *TransactionManager) getOrInitDetailsForPath(path *routes.Path) *wallettypes.RouterTransactionDetails {
	for _, desc := range tm.routerTransactions {
		if desc.RouterPath.PathIdentity() == path.PathIdentity() {
			// the path may have changed since, e.g. its fees or nonce, or it was re-evaluated after the approval
			desc.RouterPath = path
			return desc
		}
	}

	newDetails := &wallettypes.RouterTransactionDetails{
		RouterPath: path,
	}
	tm.routerTransactions = append(tm.routerTransactions, newDetails)

	return newDetails
}

func buildApprovalTxForPath(transactor transactions.TransactorIface, path *routes.Path, addressFrom common.Address,
	usedNonces map[uint64]int64, signer ethTypes.Signer) (*wallettypes.TransactionData, error) {
	lastUsedNonce := int64(-1)
	if nonce, ok := usedNonces[path.FromChain.ChainID]; ok {
		lastUsedNonce = nonce
	}

	addrTo := types.Address(path.FromToken.Address)
	approavalSendArgs := &wallettypes.SendTxArgs{
		Version: wallettypes.SendTxArgsVersion1,

		// tx fields
		From:     types.Address(addressFrom),
		To:       &addrTo,
		Value:    (*hexutil.Big)(big.NewInt(0)),
		Data:     path.ApprovalPackedData,
		Nonce:    path.ApprovalTxNonce,
		Gas:      (*hexutil.Uint64)(&path.ApprovalGasAmount),
		ValueOut: (*hexutil.Big)(big.NewInt(0)),

		// additional fields version 1
		FromChainID: path.FromChain.ChainID,
		FromToken:   path.FromToken,
	}

	// set appropriate fields based on EIP-1559 compatibility of the chai
	if !path.FromChain.EIP1559Enabled {
		approavalSendArgs.GasPrice = path.ApprovalGasPrice
	} else {
		approavalSendArgs.MaxFeePerGas = path.ApprovalMaxFeesPerGas
		approavalSendArgs.MaxPriorityFeePerGas = path.ApprovalPriorityFee
	}

	builtApprovalTx, usedNonce, err := transactor.ValidateAndBuildTransaction(approavalSendArgs.FromChainID, *approavalSendArgs, lastUsedNonce)
	if err != nil {
		return nil, err
	}
	approvalTxHash := signer.Hash(builtApprovalTx)
	usedNonces[path.FromChain.ChainID] = int64(usedNonce)

	return &wallettypes.TransactionData{
		TxArgs:     approavalSendArgs,
		Tx:         builtApprovalTx,
		HashToSign: types.Hash(approvalTxHash),
	}, nil
}

func buildTxForPath(path *routes.Path, pathProcessors map[string]pathprocessor.PathProcessor,
	usedNonces map[uint64]int64, signer ethTypes.Signer, processorInputParams *pathprocessor.ProcessorInputParams) (*wallettypes.TransactionData, error) {

	lastUsedNonce := int64(-1)
	if nonce, ok := usedNonces[path.FromChain.ChainID]; ok {
		lastUsedNonce = nonce
	}

	sendArgs := &wallettypes.SendTxArgs{
		Version: wallettypes.SendTxArgsVersion1,

		// tx fields
		From:  types.Address(processorInputParams.FromAddr),
		Value: path.AmountIn,
		Data:  path.TxPackedData,
		Nonce: path.TxNonce,
		Gas:   (*hexutil.Uint64)(&path.TxGasAmount),

		// additional fields version 1
		FromToken:          path.FromToken,
		ToToken:            path.ToToken,
		ValueIn:            path.AmountIn,
		ValueOut:           path.AmountOut,
		FromChainID:        path.FromChain.ChainID,
		ToChainID:          path.ToChain.ChainID,
		SlippagePercentage: processorInputParams.SlippagePercentage,
	}

	if !path.FromChain.EIP1559Enabled {
		sendArgs.GasPrice = path.TxGasPrice
	} else {
		sendArgs.MaxFeePerGas = path.TxMaxFeesPerGas
		sendArgs.MaxPriorityFeePerGas = path.TxPriorityFee
	}

	isContractDeployment := path.ProcessorName == pathProcessorCommon.ProcessorCommunityDeployCollectiblesName ||
		path.ProcessorName == pathProcessorCommon.ProcessorCommunityDeployAssetsName
	if !isContractDeployment {
		addrTo := types.Address(processorInputParams.ToAddr)
		sendArgs.To = &addrTo
	}

	if path.FromToken != nil {
		sendArgs.ToContractAddress = types.Address(path.FromToken.Address)

		// special handling for transfer tx if selected token is not ETH
		// TODO: we should fix that in the trasactor, but till then, the best place to handle it is here
		if !path.FromToken.IsNative() {
			sendArgs.Value = (*hexutil.Big)(big.NewInt(0))

			if path.ProcessorName == pathProcessorCommon.ProcessorTransferName ||
				path.ProcessorName == pathProcessorCommon.ProcessorStickersBuyName ||
				path.ProcessorName == pathProcessorCommon.ProcessorENSRegisterName ||
				path.ProcessorName == pathProcessorCommon.ProcessorERC721Name ||
				path.ProcessorName == pathProcessorCommon.ProcessorERC1155Name {
				// TODO: update functions from `TransactorIface` to use `ToContractAddress` (as an address of the contract a transaction should be sent to)
				// and `To` (as the destination address, recipient) of `SendTxArgs` struct appropriately
				toContractAddr := types.Address(path.FromToken.Address)
				sendArgs.To = &toContractAddr
			}
		} else if path.ProcessorName == pathProcessorCommon.ProcessorCommunityDeployOwnerTokenName || // special handling for community related txs, tokenID for those txs is ETH
			path.ProcessorName == pathProcessorCommon.ProcessorCommunityMintTokensName ||
			path.ProcessorName == pathProcessorCommon.ProcessorCommunityRemoteBurnName ||
			path.ProcessorName == pathProcessorCommon.ProcessorCommunityBurnName ||
			path.ProcessorName == pathProcessorCommon.ProcessorCommunitySetSignerPubKeyName {
			toContractAddr := types.Address(*path.UsedContractAddress)
			sendArgs.To = &toContractAddr
			sendArgs.ToContractAddress = toContractAddr
		}
	}

	// ENS release and set-pubkey call the registrar and the name's resolver, not the token contract.
	if path.ProcessorName == pathProcessorCommon.ProcessorENSReleaseName ||
		path.ProcessorName == pathProcessorCommon.ProcessorENSPublicKeyName {
		if path.UsedContractAddress == nil {
			return nil, fmt.Errorf("%s: missing ENS contract address", path.ProcessorName)
		}
		toContractAddr := types.Address(*path.UsedContractAddress)
		sendArgs.To = &toContractAddr
		sendArgs.ToContractAddress = toContractAddr
	}

	builtTx, usedNonce, err := pathProcessors[path.ProcessorName].BuildTransactionV2(sendArgs, lastUsedNonce)
	if err != nil {
		return nil, err
	}
	txHash := signer.Hash(builtTx)
	usedNonces[path.FromChain.ChainID] = int64(usedNonce)

	return &wallettypes.TransactionData{
		TxArgs:     sendArgs,
		Tx:         builtTx,
		HashToSign: types.Hash(txHash),
	}, nil
}

// checkGasEstimatesFresh refuses a route whose gas estimate for a tx built now is older than
// GasEstimateMaxAge. An approval-pending path is checked on its approval only.
func checkGasEstimatesFresh(route routes.Route, approvalPlaced func(path *routes.Path) bool, now time.Time) (*routes.Path, error) {
	for _, path := range route {
		approvalPending := path.ApprovalRequired && !approvalPlaced(path)
		if !path.GasEstimateFresh(approvalPending, now) {
			return path, ErrRouteGasEstimateExpired
		}
	}
	return nil, nil
}

// checkGasCoversEstimates refuses a route that would sign a tx with less gas than the current
// estimate; an out-of-gas tx still burns its fee.
func checkGasCoversEstimates(route routes.Route, approvalPlaced func(path *routes.Path) bool) (*routes.Path, error) {
	for _, path := range route {
		approvalPending := path.ApprovalRequired && !approvalPlaced(path)
		if approvalPending && path.ApprovalGasAmount < path.EstimatedApprovalGasAmount {
			return path, ErrGasBelowEstimate
		}
		// a swap's main tx is built only once its approval is placed
		mainTxBuilt := !approvalPending || !walletCommon.IsProcessorSwap(path.ProcessorName)
		if mainTxBuilt && path.TxGasAmount < path.EstimatedTxGasAmount {
			return path, ErrGasBelowEstimate
		}
	}
	return nil, nil
}

func (tm *TransactionManager) BuildTransactionsFromRoute(route routes.Route, pathProcessors map[string]pathprocessor.PathProcessor,
	processorInputParams *pathprocessor.ProcessorInputParams) (*responses.SigningDetails, uint64, uint64, error) {
	if len(route) == 0 {
		return nil, 0, 0, ErrNoRoute
	}

	if stalePath, err := checkGasEstimatesFresh(route, tm.ApprovalPlacedForPath, time.Now()); err != nil {
		logutils.ZapLogger().Warn("BuildTransactionsFromRoute: gas estimate out of date",
			zap.String("processor", stalePath.ProcessorName),
			zap.Uint64("fromChain", stalePath.FromChain.ChainID),
			zap.Time("txGasEstimatedAt", stalePath.TxGasEstimatedAt),
			zap.Time("approvalGasEstimatedAt", stalePath.ApprovalGasEstimatedAt))
		return nil, stalePath.FromChain.ChainID, stalePath.ToChain.ChainID, err
	}
	if lowPath, err := checkGasCoversEstimates(route, tm.ApprovalPlacedForPath); err != nil {
		logutils.ZapLogger().Warn("BuildTransactionsFromRoute: gas limit below the current estimate",
			zap.String("processor", lowPath.ProcessorName),
			zap.Uint64("fromChain", lowPath.FromChain.ChainID),
			zap.Uint64("txGas", lowPath.TxGasAmount),
			zap.Uint64("txGasEstimated", lowPath.EstimatedTxGasAmount),
			zap.Uint64("approvalGas", lowPath.ApprovalGasAmount),
			zap.Uint64("approvalGasEstimated", lowPath.EstimatedApprovalGasAmount))
		return nil, lowPath.FromChain.ChainID, lowPath.ToChain.ChainID, err
	}

	accFrom, err := tm.accountsDB.GetAccountByAddress(types.Address(processorInputParams.FromAddr))
	if err != nil {
		return nil, 0, 0, err
	}

	keypair, err := tm.accountsDB.GetKeypairByKeyUID(accFrom.KeyUID)
	if err != nil {
		return nil, 0, 0, err
	}

	response := &responses.SigningDetails{
		Address:       accFrom.Address,
		AddressPath:   accFrom.Path,
		KeyUid:        accFrom.KeyUID,
		SignOnKeycard: keypair.MigratedToColdWallet(),
	}

	usedNonces := make(map[uint64]int64)
	for _, path := range route {
		signer := ethTypes.NewLondonSigner(big.NewInt(int64(path.FromChain.ChainID)))

		txDetails := tm.getOrInitDetailsForPath(path)

		// always check for approval tx first for the path and build it if needed
		if path.ApprovalRequired && !txDetails.IsApprovalPlaced() {
			if err = tm.checkNonceFree(path.FromChain.ChainID, accFrom.Address, path.ApprovalTxNonce, path.ApprovalTxNonceChosen); err != nil {
				return nil, path.FromChain.ChainID, path.ToChain.ChainID, err
			}
			txDetails.ApprovalTxData, err = buildApprovalTxForPath(tm.transactor, path, processorInputParams.FromAddr, usedNonces, signer)
			if err != nil {
				return nil, path.FromChain.ChainID, path.ToChain.ChainID, err
			}
			response.Hashes = append(response.Hashes, txDetails.ApprovalTxData.HashToSign)

			// if approval is needed for swap, we cannot build the swap tx before the approval tx is mined
			if walletCommon.IsProcessorSwap(path.ProcessorName) {
				continue
			}
		}

		if err = tm.checkNonceFree(path.FromChain.ChainID, accFrom.Address, path.TxNonce, path.TxNonceChosen); err != nil {
			return nil, path.FromChain.ChainID, path.ToChain.ChainID, err
		}

		// build tx for the path
		txDetails.TxData, err = buildTxForPath(path, pathProcessors, usedNonces, signer, processorInputParams)
		if err != nil {
			return nil, path.FromChain.ChainID, path.ToChain.ChainID, err
		}
		response.Hashes = append(response.Hashes, txDetails.TxData.HashToSign)
	}

	return response, 0, 0, nil
}

func getSignatureForTxHash(txHash string, signatures map[string]requests.SignatureDetails) ([]byte, error) {
	sigDetails, ok := signatures[txHash]
	if !ok {
		err := &errors.ErrorResponse{
			Code:    ErrMissingSignatureForTx.Code,
			Details: fmt.Sprintf(ErrMissingSignatureForTx.Details, txHash),
		}
		return nil, err
	}

	err := sigDetails.Validate()
	if err != nil {
		return nil, err
	}

	rBytes, _ := hex.DecodeString(sigDetails.R)
	sBytes, _ := hex.DecodeString(sigDetails.S)
	vByte := byte(0)
	if sigDetails.V == "01" {
		vByte = 1
	}

	signature := make([]byte, crypto.SignatureLength)
	copy(signature[32-len(rBytes):32], rBytes)
	copy(signature[64-len(rBytes):64], sBytes)
	signature[64] = vByte

	return signature, nil
}

func validateAndAddSignature(txData *wallettypes.TransactionData, signatures map[string]requests.SignatureDetails) error {
	if txData != nil && !txData.IsTxPlaced() {
		var err error
		txData.Signature, err = getSignatureForTxHash(txData.HashToSign.String(), signatures)
		if err != nil {
			return err
		}
	}

	return nil
}

func (tm *TransactionManager) ValidateAndAddSignaturesToRouterTransactions(signatures map[string]requests.SignatureDetails) (uint64, uint64, error) {
	if len(tm.routerTransactions) == 0 {
		return 0, 0, ErrNoTrsansactionsBeingBuilt
	}

	// check if all transactions have been signed
	var err error
	for _, desc := range tm.routerTransactions {
		err = validateAndAddSignature(desc.ApprovalTxData, signatures)
		if err != nil {
			return desc.RouterPath.FromChain.ChainID, desc.RouterPath.ToChain.ChainID, err
		}

		err = validateAndAddSignature(desc.TxData, signatures)
		if err != nil {
			return desc.RouterPath.FromChain.ChainID, desc.RouterPath.ToChain.ChainID, err
		}
	}

	return 0, 0, nil
}

func addSignatureAndSendTransaction(
	transactor transactions.TransactorIface,
	txData *wallettypes.TransactionData,
	isApproval bool,
	processorName string) (*responses.RouterSentTransaction, error) {
	var txWithSignature *ethTypes.Transaction
	var err error

	txWithSignature, err = transactor.AddSignatureToTransaction(txData.TxArgs.FromChainID, txData.Tx, txData.Signature)
	if err != nil {
		return nil, err
	}
	txData.Tx = txWithSignature

	txData.SentHash, err = transactor.SendTransactionWithSignature(txData.TxArgs, txWithSignature)
	if err != nil {
		return nil, err
	}

	if txWithSignature.To() == nil {
		toAddr := crypto.CreateAddress(txData.TxArgs.From, txData.Tx.Nonce())
		txData.TxArgs.To = &toAddr
	}

	return responses.NewRouterSentTransaction(txData.TxArgs, txData.SentHash, isApproval, processorName), nil
}

func (tm *TransactionManager) SendRouterTransactions(ctx context.Context) (transactions []*responses.RouterSentTransaction, fromChainID uint64, toChainID uint64, err error) {
	transactions = make([]*responses.RouterSentTransaction, 0)

	// send transactions
	for _, desc := range tm.routerTransactions {
		fromChainID = desc.RouterPath.FromChain.ChainID
		toChainID = desc.RouterPath.ToChain.ChainID
		if desc.ApprovalTxData != nil && !desc.IsApprovalPlaced() {
			var response *responses.RouterSentTransaction
			response, err = addSignatureAndSendTransaction(tm.transactor, desc.ApprovalTxData, true, desc.RouterPath.ProcessorName)
			if err != nil {
				err = nonceTakenError(err, desc.RouterPath.ApprovalTxNonceChosen, len(transactions) > 0)
				return
			}

			transactions = append(transactions, response)

			// if approval is needed for swap, then we need to wait for the approval tx to be mined before sending the swap tx
			if walletCommon.IsProcessorSwap(desc.RouterPath.ProcessorName) {
				continue
			}
		}

		if desc.TxData != nil && !desc.IsTxPlaced() {
			var response *responses.RouterSentTransaction
			response, err = addSignatureAndSendTransaction(tm.transactor, desc.TxData, false, desc.RouterPath.ProcessorName)
			if err != nil {
				err = nonceTakenError(err, desc.RouterPath.TxNonceChosen, len(transactions) > 0)
				return
			}

			transactions = append(transactions, response)
		}
	}

	return
}

func (tm *TransactionManager) GetRouterTransactions() []*wallettypes.RouterTransactionDetails {
	return tm.routerTransactions
}
