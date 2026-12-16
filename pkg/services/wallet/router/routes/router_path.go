package routes

import (
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/wallet/requests"
	"github.com/status-im/status-go/pkg/services/wallet/router/fees"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

type Path struct {
	RouterInputParamsUuid string
	ProcessorName         string
	Tool                  string            // Underlying provider/tool used within the processor (e.g. LI.FI's "1inch"); empty if not applicable
	FromChain             *params.Network   // Source chain
	ToChain               *params.Network   // Destination chain
	FromToken             *tokentypes.Token // Source token
	ToToken               *tokentypes.Token // Destination token, set if applicable
	AmountIn              *hexutil.Big      // Amount that will be sent from the source chain
	AmountOut             *hexutil.Big      // Amount that will be received on the destination chain

	SuggestedNonEIP1559Fees         *fees.NonEIP1559Fees // Suggested fees for non EIP-1559 compatible chains
	SuggestedLevelsForMaxFeesPerGas *fees.MaxFeesLevels  // Suggested max fees by the network (in base unit of the chain eg. WEI for ETH or BNB)
	SuggestedMinPriorityFee         *hexutil.Big         // Suggested min priority fee by the network (in base unit of the chain eg. WEI for ETH or BNB)
	SuggestedMaxPriorityFee         *hexutil.Big         // Suggested max priority fee by the network (in base unit of the chain eg. WEI for ETH or BNB)
	SuggestedTxNonce                *hexutil.Uint64      // Suggested nonce for the transaction
	SuggestedTxGasAmount            uint64               // Suggested gas amount for the transaction
	SuggestedApprovalTxNonce        *hexutil.Uint64      // Suggested nonce for the approval transaction
	SuggestedApprovalGasAmount      uint64               // Suggested gas amount for the approval transaction
	EstimatedTxGasAmount            uint64               // Raw node estimate behind SuggestedTxGasAmount; 0 for a stand-in
	EstimatedApprovalGasAmount      uint64               // Raw node estimate behind SuggestedApprovalGasAmount
	RecipientIsNewAccount           bool                 // The new recipient makes the transfer cost more gas
	CurrentBaseFee                  *hexutil.Big         // Current network base fee (in base unit of the chain eg. WEI for ETH or BNB)
	UsedContractAddress             *common.Address      // Address of the contract that will be used for the transaction

	TxPackedData    []byte          // Packed data for the transaction
	TxNonce         *hexutil.Uint64 // Nonce for the transaction
	TxNonceChosen   bool            `json:"-"` // By the user, not suggested
	TxGasPrice      *hexutil.Big    // Gas price for the transaction (in base unit of the chain eg. WEI for ETH or BNB)
	TxGasFeeMode    fees.GasFeeMode // Gas fee mode for the transaction
	TxMaxFeesPerGas *hexutil.Big    // Max fees per gas (determined by client via GasFeeMode, in base unit of the chain eg. WEI for ETH or BNB)
	TxBaseFee       *hexutil.Big    // Base fee for the transaction (in base unit of the chain eg. WEI for ETH or BNB)
	TxPriorityFee   *hexutil.Big    // Priority fee for the transaction (in base unit of the chain eg. WEI for ETH or BNB)
	TxGasAmount     uint64          // Gas used for the transaction
	TxBonderFees    *hexutil.Big    // Bonder fees for the transaction - used for Hop bridge (in selected token)
	TxTokenFees     *hexutil.Big    // Token fees for the transaction - used for bridges (represent the difference between the amount in and the amount out, in selected token)
	TxEstimatedTime uint            // Estimated time for the transaction in seconds

	RouteExecutionDuration uint // Provider-reported time (in seconds) the route itself takes to execute once the tx is included (e.g. bridging); 0 when unknown or instant

	TxFee   *hexutil.Big // fee for the transaction (includes tx fee only, doesn't include approval fees, l1 fees, l1 approval fees, token fees or bonders fees, in base unit of the chain eg. WEI for ETH or BNB)
	TxL1Fee *hexutil.Big // L1 fee for the transaction - used for for transactions placed on L2 chains (in base unit of the chain eg. WEI for ETH or BNB)

	ApprovalRequired        bool            // Is approval required for the transaction
	SentApprovalNonce       *hexutil.Uint64 `json:"-"` // Nonce of the approval if it is already sent
	ApprovalAmountRequired  *hexutil.Big    // Amount required for the approval transaction
	ApprovalContractAddress *common.Address // Address of the contract that will be used for the approval transaction, the same as UsedContractAddress. We can remove this field and use UsedContractAddress instead.
	ApprovalPackedData      []byte          // Packed data for the approval transaction
	ApprovalTxNonce         *hexutil.Uint64 // Nonce for the transaction
	ApprovalTxNonceChosen   bool            `json:"-"` // By the user, not suggested
	ApprovalGasPrice        *hexutil.Big    // Gas price for the approval transaction (in base unit of the chain eg. WEI for ETH or BNB)
	ApprovalGasFeeMode      fees.GasFeeMode // Gas fee mode for the approval transaction
	ApprovalMaxFeesPerGas   *hexutil.Big    // Max fees per gas (determined by client via GasFeeMode, in base unit of the chain eg. WEI for ETH or BNB)
	ApprovalBaseFee         *hexutil.Big    // Base fee for the approval transaction (in base unit of the chain eg. WEI for ETH or BNB)
	ApprovalPriorityFee     *hexutil.Big    // Priority fee for the approval transaction (in base unit of the chain eg. WEI for ETH or BNB)
	ApprovalGasAmount       uint64          // Gas used for the approval transaction
	ApprovalEstimatedTime   uint            // Estimated time for the approval transaction in seconds

	ApprovalFee   *hexutil.Big // Total fee for the approval transaction (includes approval tx fees only, doesn't include approval l1 fees, in base unit of the chain eg. WEI for ETH or BNB)
	ApprovalL1Fee *hexutil.Big // L1 fee for the approval transaction - used for for transactions placed on L2 chains (in base unit of the chain eg. WEI for ETH or BNB)

	TxTotalFee *hexutil.Big // Total fee for the transaction (includes tx fees, approval fees, l1 fees, l1 approval fees, in base unit of the chain eg. WEI for ETH or BNB)

	RequiredTokenBalance  *big.Int // (in selected token)
	RequiredNativeBalance *big.Int // (in base unit of the chain eg. WEI for ETH or BNB)
	SubtractFees          bool

	// AmountInOriginal is the built-for amount; with SubtractFees, AmountIn is recomputed from it.
	AmountInOriginal *hexutil.Big `json:"-"`
	// When the main / approval tx gas was last estimated; see GasEstimateFresh.
	TxGasEstimatedAt       time.Time `json:"-"`
	ApprovalGasEstimatedAt time.Time `json:"-"`
	// TxGasEstimatedValue is the amount the main tx gas was estimated with.
	TxGasEstimatedValue *hexutil.Big `json:"-"`

	// used internally
	communityParams *requests.CommunityRouteInputParams
}

func (p *Path) PathIdentity() string {
	var communityID string
	if p.communityParams != nil {
		communityID = p.communityParams.ID()
	}
	return fmt.Sprintf("%s-%s-%d-%s", p.RouterInputParamsUuid, p.ProcessorName, p.FromChain.ChainID, communityID)
}

func (p *Path) TxIdentityKey(approval bool) string {
	return fmt.Sprintf("%s-%v", p.PathIdentity(), approval)
}

func (p *Path) Equal(o *Path) bool {
	return p.FromChain.ChainID == o.FromChain.ChainID && p.ToChain.ChainID == o.ToChain.ChainID
}

func (p *Path) SetCommunityParams(params *requests.CommunityRouteInputParams) {
	p.communityParams = params
}

func (p *Path) GetCommunityParams() *requests.CommunityRouteInputParams {
	return p.communityParams
}

func (p *Path) Copy() *Path {
	newPath := &Path{
		RouterInputParamsUuid:      p.RouterInputParamsUuid,
		ProcessorName:              p.ProcessorName,
		Tool:                       p.Tool,
		SuggestedTxGasAmount:       p.SuggestedTxGasAmount,
		SuggestedApprovalGasAmount: p.SuggestedApprovalGasAmount,
		EstimatedTxGasAmount:       p.EstimatedTxGasAmount,
		EstimatedApprovalGasAmount: p.EstimatedApprovalGasAmount,
		RecipientIsNewAccount:      p.RecipientIsNewAccount,
		TxGasFeeMode:               p.TxGasFeeMode,
		TxGasAmount:                p.TxGasAmount,
		TxEstimatedTime:            p.TxEstimatedTime,
		RouteExecutionDuration:     p.RouteExecutionDuration,
		ApprovalRequired:           p.ApprovalRequired,
		TxNonceChosen:              p.TxNonceChosen,
		ApprovalTxNonceChosen:      p.ApprovalTxNonceChosen,
		ApprovalGasFeeMode:         p.ApprovalGasFeeMode,
		ApprovalGasAmount:          p.ApprovalGasAmount,
		ApprovalEstimatedTime:      p.ApprovalEstimatedTime,
		SubtractFees:               p.SubtractFees,
		TxGasEstimatedAt:           p.TxGasEstimatedAt,
		ApprovalGasEstimatedAt:     p.ApprovalGasEstimatedAt,
	}

	if p.AmountInOriginal != nil {
		newPath.AmountInOriginal = (*hexutil.Big)(big.NewInt(0).Set(p.AmountInOriginal.ToInt()))
	}

	if p.TxGasEstimatedValue != nil {
		newPath.TxGasEstimatedValue = (*hexutil.Big)(big.NewInt(0).Set(p.TxGasEstimatedValue.ToInt()))
	}

	if p.FromChain != nil {
		newPath.FromChain = &params.Network{}
		*newPath.FromChain = *p.FromChain
	}

	if p.ToChain != nil {
		newPath.ToChain = &params.Network{}
		*newPath.ToChain = *p.ToChain
	}

	if p.FromToken != nil {
		newPath.FromToken = &tokentypes.Token{}
		*newPath.FromToken = *p.FromToken
	}

	if p.ToToken != nil {
		newPath.ToToken = &tokentypes.Token{}
		*newPath.ToToken = *p.ToToken
	}

	if p.AmountIn != nil {
		newPath.AmountIn = (*hexutil.Big)(big.NewInt(0).Set(p.AmountIn.ToInt()))
	}

	if p.AmountOut != nil {
		newPath.AmountOut = (*hexutil.Big)(big.NewInt(0).Set(p.AmountOut.ToInt()))
	}

	if p.SuggestedNonEIP1559Fees != nil {
		newPath.SuggestedNonEIP1559Fees = &fees.NonEIP1559Fees{}
		if p.SuggestedNonEIP1559Fees.GasPrice != nil {
			newPath.SuggestedNonEIP1559Fees.GasPrice = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedNonEIP1559Fees.GasPrice.ToInt()))
		}
		newPath.SuggestedNonEIP1559Fees.EstimatedTime = p.SuggestedNonEIP1559Fees.EstimatedTime
	}

	if p.SuggestedLevelsForMaxFeesPerGas != nil {
		newPath.SuggestedLevelsForMaxFeesPerGas = &fees.MaxFeesLevels{}
		if p.SuggestedLevelsForMaxFeesPerGas.Low != nil {
			newPath.SuggestedLevelsForMaxFeesPerGas.Low = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedLevelsForMaxFeesPerGas.Low.ToInt()))
		}
		if p.SuggestedLevelsForMaxFeesPerGas.LowPriority != nil {
			newPath.SuggestedLevelsForMaxFeesPerGas.LowPriority = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedLevelsForMaxFeesPerGas.LowPriority.ToInt()))
		}
		newPath.SuggestedLevelsForMaxFeesPerGas.LowEstimatedTime = p.SuggestedLevelsForMaxFeesPerGas.LowEstimatedTime
		if p.SuggestedLevelsForMaxFeesPerGas.Medium != nil {
			newPath.SuggestedLevelsForMaxFeesPerGas.Medium = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedLevelsForMaxFeesPerGas.Medium.ToInt()))
		}
		if p.SuggestedLevelsForMaxFeesPerGas.MediumPriority != nil {
			newPath.SuggestedLevelsForMaxFeesPerGas.MediumPriority = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedLevelsForMaxFeesPerGas.MediumPriority.ToInt()))
		}
		newPath.SuggestedLevelsForMaxFeesPerGas.MediumEstimatedTime = p.SuggestedLevelsForMaxFeesPerGas.MediumEstimatedTime
		if p.SuggestedLevelsForMaxFeesPerGas.High != nil {
			newPath.SuggestedLevelsForMaxFeesPerGas.High = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedLevelsForMaxFeesPerGas.High.ToInt()))
		}
		if p.SuggestedLevelsForMaxFeesPerGas.HighPriority != nil {
			newPath.SuggestedLevelsForMaxFeesPerGas.HighPriority = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedLevelsForMaxFeesPerGas.HighPriority.ToInt()))
		}
		newPath.SuggestedLevelsForMaxFeesPerGas.HighEstimatedTime = p.SuggestedLevelsForMaxFeesPerGas.HighEstimatedTime
	}

	if p.SuggestedMinPriorityFee != nil {
		newPath.SuggestedMinPriorityFee = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedMinPriorityFee.ToInt()))
	}

	if p.SuggestedMaxPriorityFee != nil {
		newPath.SuggestedMaxPriorityFee = (*hexutil.Big)(big.NewInt(0).Set(p.SuggestedMaxPriorityFee.ToInt()))
	}

	if p.SentApprovalNonce != nil {
		sentApprovalNonce := *p.SentApprovalNonce
		newPath.SentApprovalNonce = &sentApprovalNonce
	}

	if p.SuggestedTxNonce != nil {
		SuggestedTxNonce := *p.SuggestedTxNonce
		newPath.SuggestedTxNonce = &SuggestedTxNonce
	}

	if p.SuggestedApprovalTxNonce != nil {
		SuggestedApprovalTxNonce := *p.SuggestedApprovalTxNonce
		newPath.SuggestedApprovalTxNonce = &SuggestedApprovalTxNonce
	}

	if p.CurrentBaseFee != nil {
		newPath.CurrentBaseFee = (*hexutil.Big)(big.NewInt(0).Set(p.CurrentBaseFee.ToInt()))
	}

	if p.TxPackedData != nil {
		newPath.TxPackedData = make([]byte, len(p.TxPackedData))
		copy(newPath.TxPackedData, p.TxPackedData)
	}

	if p.TxNonce != nil {
		txNonce := *p.TxNonce
		newPath.TxNonce = &txNonce
	}

	if p.TxGasPrice != nil {
		newPath.TxGasPrice = (*hexutil.Big)(big.NewInt(0).Set(p.TxGasPrice.ToInt()))
	}

	if p.TxMaxFeesPerGas != nil {
		newPath.TxMaxFeesPerGas = (*hexutil.Big)(big.NewInt(0).Set(p.TxMaxFeesPerGas.ToInt()))
	}

	if p.UsedContractAddress != nil {
		addr := common.HexToAddress(p.UsedContractAddress.Hex())
		newPath.UsedContractAddress = &addr
	}

	if p.TxBaseFee != nil {
		newPath.TxBaseFee = (*hexutil.Big)(big.NewInt(0).Set(p.TxBaseFee.ToInt()))
	}

	if p.TxPriorityFee != nil {
		newPath.TxPriorityFee = (*hexutil.Big)(big.NewInt(0).Set(p.TxPriorityFee.ToInt()))
	}

	if p.TxBonderFees != nil {
		newPath.TxBonderFees = (*hexutil.Big)(big.NewInt(0).Set(p.TxBonderFees.ToInt()))
	}

	if p.TxTokenFees != nil {
		newPath.TxTokenFees = (*hexutil.Big)(big.NewInt(0).Set(p.TxTokenFees.ToInt()))
	}

	if p.TxFee != nil {
		newPath.TxFee = (*hexutil.Big)(big.NewInt(0).Set(p.TxFee.ToInt()))
	}

	if p.TxL1Fee != nil {
		newPath.TxL1Fee = (*hexutil.Big)(big.NewInt(0).Set(p.TxL1Fee.ToInt()))
	}

	if p.ApprovalAmountRequired != nil {
		newPath.ApprovalAmountRequired = (*hexutil.Big)(big.NewInt(0).Set(p.ApprovalAmountRequired.ToInt()))
	}

	if p.ApprovalContractAddress != nil {
		addr := common.HexToAddress(p.ApprovalContractAddress.Hex())
		newPath.ApprovalContractAddress = &addr
	}

	if p.ApprovalPackedData != nil {
		newPath.ApprovalPackedData = make([]byte, len(p.ApprovalPackedData))
		copy(newPath.ApprovalPackedData, p.ApprovalPackedData)
	}

	if p.ApprovalTxNonce != nil {
		approvalTxNonce := *p.ApprovalTxNonce
		newPath.ApprovalTxNonce = &approvalTxNonce
	}

	if p.ApprovalGasPrice != nil {
		newPath.ApprovalGasPrice = (*hexutil.Big)(big.NewInt(0).Set(p.ApprovalGasPrice.ToInt()))
	}

	if p.ApprovalMaxFeesPerGas != nil {
		newPath.ApprovalMaxFeesPerGas = (*hexutil.Big)(big.NewInt(0).Set(p.ApprovalMaxFeesPerGas.ToInt()))
	}

	if p.ApprovalBaseFee != nil {
		newPath.ApprovalBaseFee = (*hexutil.Big)(big.NewInt(0).Set(p.ApprovalBaseFee.ToInt()))
	}

	if p.ApprovalPriorityFee != nil {
		newPath.ApprovalPriorityFee = (*hexutil.Big)(big.NewInt(0).Set(p.ApprovalPriorityFee.ToInt()))
	}

	if p.ApprovalFee != nil {
		newPath.ApprovalFee = (*hexutil.Big)(big.NewInt(0).Set(p.ApprovalFee.ToInt()))
	}

	if p.ApprovalL1Fee != nil {
		newPath.ApprovalL1Fee = (*hexutil.Big)(big.NewInt(0).Set(p.ApprovalL1Fee.ToInt()))
	}

	if p.TxTotalFee != nil {
		newPath.TxTotalFee = (*hexutil.Big)(big.NewInt(0).Set(p.TxTotalFee.ToInt()))
	}

	if p.RequiredTokenBalance != nil {
		newPath.RequiredTokenBalance = big.NewInt(0).Set(p.RequiredTokenBalance)
	}

	if p.RequiredNativeBalance != nil {
		newPath.RequiredNativeBalance = big.NewInt(0).Set(p.RequiredNativeBalance)
	}

	if p.communityParams != nil {
		newPath.communityParams = p.communityParams.Copy()
	}

	return newPath
}
