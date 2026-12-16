package commands

//go:generate go tool mockgen -source=send_transaction.go -destination=mock/send_transaction.go -package=mock_commands

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/pkg/services/connector/chainutils"
	persistence "github.com/status-im/status-go/pkg/services/connector/database"
	"github.com/status-im/status-go/pkg/services/wallet/router/fees"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

var (
	ErrParamsFromAddressIsNotShared = errors.New("from parameter address is not dApp's shared account")
	ErrNoTransactionParamsFound     = errors.New("no transaction in params found")
	ErrSendingParamsInvalid         = errors.New("sending params are invalid")
)

type SendTransactionCommand struct {
	ethClientGetter chainutils.EthClientGetter
	nonceGetter     chainutils.NonceGetter
	feeManager      chainutils.FeeManager
	db              *sql.DB
	clientHandler   ClientSideHandlerInterface
}

func NewSendTransactionCommand(db *sql.DB, ethClientGetter chainutils.EthClientGetter, nonceGetter chainutils.NonceGetter, feeManager chainutils.FeeManager, clientHandler ClientSideHandlerInterface) *SendTransactionCommand {
	return &SendTransactionCommand{
		db:              db,
		ethClientGetter: ethClientGetter,
		nonceGetter:     nonceGetter,
		feeManager:      feeManager,
		clientHandler:   clientHandler,
	}
}

func (r *RPCRequest) getSendTransactionParams() (*wallettypes.SendTxArgs, error) {
	if r.Params == nil || len(r.Params) == 0 {
		return nil, ErrEmptyRPCParams
	}

	paramMap, ok := r.Params[0].(map[string]interface{})
	if !ok {
		return nil, ErrNoTransactionParamsFound
	}

	paramBytes, err := json.Marshal(paramMap)
	if err != nil {
		return nil, fmt.Errorf("error marshalling first transaction param: %v", err)
	}

	var sendTxArgs wallettypes.SendTxArgs
	err = json.Unmarshal(paramBytes, &sendTxArgs)
	if err != nil {
		return nil, fmt.Errorf("error unmarshalling first transaction param to SendTxArgs: %v", err)
	}

	return &sendTxArgs, nil
}

func (c *SendTransactionCommand) Execute(ctx context.Context, request RPCRequest) (interface{}, error) {
	err := request.Validate()
	if err != nil {
		return "", err
	}

	dApp, err := persistence.SelectDApp(c.db, request.URL, request.ClientID)
	if err != nil {
		return "", err
	}

	if dApp == nil {
		return "", ErrDAppIsNotPermittedByUser
	}

	params, err := request.getSendTransactionParams()
	if err != nil {
		return "", err
	}

	if !params.Valid() {
		return "", ErrSendingParamsInvalid
	}

	if params.From != dApp.SharedAccount {
		return "", ErrParamsFromAddressIsNotShared
	}

	if params.Value == nil {
		params.Value = (*hexutil.Big)(big.NewInt(0))
	}

	if params.GasPrice == nil || (params.MaxFeePerGas == nil && params.MaxPriorityFeePerGas == nil) {
		fetchedFees, _, _, err := c.feeManager.SuggestedFees(ctx, dApp.ChainID, common.Address(dApp.SharedAccount))
		if err != nil {
			return "", err
		}

		if !fetchedFees.EIP1559Enabled {
			params.GasPrice = (*hexutil.Big)(fetchedFees.GasPrice)
		} else {
			maxFees, priorityFee, _, err := fetchedFees.FeeFor(fees.GasFeeMedium)
			if err != nil {
				return "", err
			}
			params.MaxFeePerGas = (*hexutil.Big)(maxFees)
			params.MaxPriorityFeePerGas = (*hexutil.Big)(priorityFee)
		}
	}

	if params.Nonce == nil {
		nonce, err := c.nonceGetter.NextNonce(ctx, c.ethClientGetter, dApp.ChainID, dApp.SharedAccount)
		if err != nil {
			return "", err
		}

		params.Nonce = (*hexutil.Uint64)(&nonce)
	}

	hash, err := c.clientHandler.RequestSendTransaction(signal.ConnectorDApp{
		URL:      request.URL,
		Name:     request.Name,
		IconURL:  request.IconURL,
		ClientID: request.ClientID,
	}, dApp.ChainID, params)
	if err != nil {
		return "", err
	}
	return hash.String(), nil
}
