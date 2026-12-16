package transactions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/afex/hystrix-go/hystrix"
	"github.com/brianvoe/gofakeit/v7"

	accsmanagement "github.com/status-im/status-go/internal/accounts-management"
	"github.com/status-im/status-go/internal/accounts-management/generator"
	accsmanagementtypes "github.com/status-im/status-go/internal/accounts-management/types"
	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/db/walletdb"
	"github.com/status-im/status-go/internal/rpc/chain"
	"github.com/status-im/status-go/internal/rpc/chain/ethclient"
	mock_ethclient "github.com/status-im/status-go/internal/rpc/chain/ethclient/mock/client/ethclient"
	"github.com/status-im/status-go/internal/rpc/chain/rpclimiter"
	mock_rpcclient "github.com/status-im/status-go/internal/rpc/mock/client"
	"github.com/status-im/status-go/internal/testutils"
	fake "github.com/status-im/status-go/internal/transactions/fake"

	"github.com/stretchr/testify/suite"
	"go.uber.org/mock/gomock"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"
	gethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	gethparams "github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker"
	mock_pendingtxtracker "github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker/mock"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

func TestTransactorSuite(t *testing.T) {
	suite.Run(t, new(TransactorSuite))
}

type TransactorSuite struct {
	suite.Suite
	server            *gethrpc.Server
	client            *gethrpc.Client
	txServiceMockCtrl *gomock.Controller
	txServiceMock     *fake.MockPublicTransactionPoolAPI
	nodeConfig        *params.NodeConfig

	manager *Transactor
}

func (s *TransactorSuite) SetupTest() {
	s.txServiceMockCtrl = gomock.NewController(s.T())

	s.server, s.txServiceMock = fake.NewTestServer(s.txServiceMockCtrl)
	s.client = gethrpc.DialInProc(s.server)

	// expected by simulated backend
	chainID := gethparams.AllEthashProtocolChanges.ChainID.Uint64()

	ethClients := []ethclient.RPSLimitedEthClientInterface{
		ethclient.NewRPSLimitedEthClient(s.client, rpclimiter.NewRPCRpsLimiter(nil), "local-1-chain-id-1-circuit", "local-1-chain-id-1-provider"),
	}
	localClient := chain.NewClient(ethClients, chainID, nil)
	ethClientGetter := mock_rpcclient.NewMockEthClientGetter(s.txServiceMockCtrl)
	ethClientGetter.EXPECT().EthClient(chainID).Return(localClient, nil).AnyTimes()

	var err error
	s.nodeConfig, err = params.NewNodeConfig("/tmp", chainID)
	s.Require().NoError(err)
	err = s.nodeConfig.Validate()
	s.Require().NoError(err)

	s.manager = NewTransactor()
	s.manager.SetEthClientGetter(ethClientGetter, time.Second)
}

func (s *TransactorSuite) TearDownTest() {
	s.txServiceMockCtrl.Finish()
	s.server.Stop()
	s.client.Close()
}

var (
	testGas      = hexutil.Uint64(defaultGas + 1)
	testGasPrice = (*hexutil.Big)(big.NewInt(10))
	testNonce    = hexutil.Uint64(10)
)

func (s *TransactorSuite) setupTransactionPoolAPI(args wallettypes.SendTxArgs, returnNonce, resultNonce hexutil.Uint64, account *generator.Account, txErr error) {
	// Expect calls to gas functions only if there are no user defined values.
	// And also set the expected gas and gas price for RLP encoding the expected tx.
	var usedGas hexutil.Uint64
	var usedGasPrice *big.Int
	s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), gomock.Eq(common.Address(account.Address())), gethrpc.PendingBlockNumber).Return(&returnNonce, nil)
	if !args.IsDynamicFeeTx() {
		if args.GasPrice == nil {
			usedGasPrice = (*big.Int)(testGasPrice)
			s.txServiceMock.EXPECT().GasPrice(gomock.Any()).Return(testGasPrice, nil)
		} else {
			usedGasPrice = (*big.Int)(args.GasPrice)
		}
	}

	if args.Gas == nil {
		s.txServiceMock.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).Return(testGas, nil)
		usedGas = testGas
	} else {
		usedGas = *args.Gas
	}
	// Prepare the transaction and RLP encode it.
	data := s.rlpEncodeTx(args, s.nodeConfig, account, &resultNonce, usedGas, usedGasPrice)
	// Expect the RLP encoded transaction.
	s.txServiceMock.EXPECT().SendRawTransaction(gomock.Any(), data).Return(common.Hash{}, txErr)
}

func (s *TransactorSuite) rlpEncodeTx(args wallettypes.SendTxArgs, config *params.NodeConfig, account *generator.Account, nonce *hexutil.Uint64, gas hexutil.Uint64, gasPrice *big.Int) hexutil.Bytes {
	var txData gethtypes.TxData
	to := common.Address(*args.To)
	if args.IsDynamicFeeTx() {
		gasTipCap := (*big.Int)(args.MaxPriorityFeePerGas)
		gasFeeCap := (*big.Int)(args.MaxFeePerGas)

		txData = &gethtypes.DynamicFeeTx{
			Nonce:     uint64(*nonce),
			Gas:       uint64(gas),
			GasTipCap: gasTipCap,
			GasFeeCap: gasFeeCap,
			To:        &to,
			Value:     args.Value.ToInt(),
			Data:      args.GetInput(),
		}
	} else {
		txData = &gethtypes.LegacyTx{
			Nonce:    uint64(*nonce),
			GasPrice: gasPrice,
			Gas:      uint64(gas),
			To:       &to,
			Value:    args.Value.ToInt(),
			Data:     args.GetInput(),
		}
	}

	newTx := gethtypes.NewTx(txData)
	chainID := big.NewInt(int64(s.nodeConfig.NetworkID))

	signedTx, err := gethtypes.SignTx(newTx, gethtypes.NewLondonSigner(chainID), account.PrivateKey())
	s.NoError(err)
	data, err := signedTx.MarshalBinary()
	s.NoError(err)
	return hexutil.Bytes(data)
}

func (s *TransactorSuite) TestGasValues() {
	key, _ := gethcrypto.GenerateKey()
	selectedAccount := generator.NewAccount(key, nil)
	testCases := []struct {
		name                 string
		gas                  *hexutil.Uint64
		gasPrice             *hexutil.Big
		maxFeePerGas         *hexutil.Big
		maxPriorityFeePerGas *hexutil.Big
	}{
		{
			"noGasDef",
			nil,
			nil,
			nil,
			nil,
		},
		{
			"gasDefined",
			&testGas,
			nil,
			nil,
			nil,
		},
		{
			"gasPriceDefined",
			nil,
			testGasPrice,
			nil,
			nil,
		},
		{
			"nilSignTransactionSpecificArgs",
			nil,
			nil,
			nil,
			nil,
		},

		{
			"maxFeeAndPriorityset",
			nil,
			nil,
			testGasPrice,
			testGasPrice,
		},
	}

	for _, testCase := range testCases {
		s.T().Run(testCase.name, func(t *testing.T) {
			s.SetupTest()
			args := wallettypes.SendTxArgs{
				From:                 selectedAccount.Address(),
				To:                   fakeAddress(),
				Gas:                  testCase.gas,
				GasPrice:             testCase.gasPrice,
				MaxFeePerGas:         testCase.maxFeePerGas,
				MaxPriorityFeePerGas: testCase.maxPriorityFeePerGas,
			}
			s.setupTransactionPoolAPI(args, testNonce, testNonce, selectedAccount, nil)

			hash, _, err := s.manager.SendTransactionWithChainID(1337, args, -1, selectedAccount)
			s.NoError(err)
			s.False(reflect.DeepEqual(hash, common.Hash{}))
		})
	}
}

func (s *TransactorSuite) setupBuildTransactionMocks(args wallettypes.SendTxArgs, account *accsmanagementtypes.SelectedExtKey) {
	s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), gomock.Eq(common.Address(account.Address)), gethrpc.PendingBlockNumber).Return(&testNonce, nil)

	if !args.IsDynamicFeeTx() && args.GasPrice == nil {
		s.txServiceMock.EXPECT().GasPrice(gomock.Any()).Return(testGasPrice, nil)
	}

	if args.Gas == nil {
		s.txServiceMock.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).Return(testGas, nil)
	}
}

func (s *TransactorSuite) TestBuildAndValidateTransaction() {
	address1 := fakeAddress()
	address2 := fakeAddress()

	key, _ := gethcrypto.GenerateKey()
	selectedAccount := &accsmanagementtypes.SelectedExtKey{
		Address:    *address1,
		AccountKey: &accsmanagementtypes.Key{PrivateKey: key},
	}

	chainID := s.nodeConfig.NetworkID
	fromAddress := *address1
	toAddress := *address2
	value := (*hexutil.Big)(big.NewInt(10))

	expectedGasPrice := (*big.Int)(testGasPrice)
	expectedGas := uint64(testGas)
	expectedNonce := uint64(testNonce)

	s.T().Run("DynamicFeeTransaction", func(t *testing.T) {
		s.SetupTest()

		gas := hexutil.Uint64(21000)
		args := wallettypes.SendTxArgs{
			From:                 fromAddress,
			To:                   &toAddress,
			Gas:                  &gas,
			Value:                value,
			MaxFeePerGas:         testGasPrice,
			MaxPriorityFeePerGas: testGasPrice,
		}
		s.setupBuildTransactionMocks(args, selectedAccount)

		tx, _, err := s.manager.ValidateAndBuildTransaction(chainID, args, -1)
		s.NoError(err)
		s.Equal(tx.Gas(), uint64(gas), "The gas shouldn't be estimated, but should use the gas from the Tx")
		s.Equal(tx.GasFeeCap(), expectedGasPrice, "The maxFeePerGas should be the same as in the original Tx")
		s.Equal(tx.GasTipCap(), expectedGasPrice, "The maxPriorityFeePerGas should be the same as in the original Tx")
		s.Equal(tx.Type(), uint8(gethtypes.DynamicFeeTxType), "The transaction type should be DynamicFeeTxType")
	})

	s.T().Run("DynamicFeeTransaction with gas estimation", func(t *testing.T) {
		s.SetupTest()
		args := wallettypes.SendTxArgs{
			From:                 fromAddress,
			To:                   &toAddress,
			Value:                value,
			MaxFeePerGas:         testGasPrice,
			MaxPriorityFeePerGas: testGasPrice,
		}
		s.setupBuildTransactionMocks(args, selectedAccount)

		tx, _, err := s.manager.ValidateAndBuildTransaction(chainID, args, -1)
		s.NoError(err)
		s.Equal(tx.Gas(), expectedGas, "The gas should be estimated if not present in the original Tx")
		s.Equal(tx.Nonce(), expectedNonce, "The nonce should be added if not present in the original Tx")
		s.Equal(tx.GasFeeCap(), expectedGasPrice, "The maxFeePerGas should be the same as in the original Tx")
		s.Equal(tx.GasTipCap(), expectedGasPrice, "The maxPriorityFeePerGas should be the same as in the original Tx")
		s.Equal(tx.Type(), uint8(gethtypes.DynamicFeeTxType), "The transaction type should be DynamicFeeTxType")
	})

	s.T().Run("LegacyTransaction", func(t *testing.T) {
		s.SetupTest()

		gas := hexutil.Uint64(21000)
		gasPrice := (*hexutil.Big)(big.NewInt(10))
		args := wallettypes.SendTxArgs{
			From:     fromAddress,
			To:       &toAddress,
			Value:    value,
			Gas:      &gas,
			GasPrice: gasPrice,
		}
		s.setupBuildTransactionMocks(args, selectedAccount)

		tx, _, err := s.manager.ValidateAndBuildTransaction(chainID, args, -1)
		s.NoError(err)
		s.Equal(tx.Gas(), uint64(gas), "The gas shouldn't be estimated, but should use the gas from the Tx")
		s.Equal(tx.GasPrice(), expectedGasPrice, "The gasPrice should be the same as in the original Tx")
		s.Equal(tx.Type(), uint8(gethtypes.LegacyTxType), "The transaction type should be LegacyTxType")
	})
	s.T().Run("LegacyTransaction without gas estimation", func(t *testing.T) {
		s.SetupTest()

		args := wallettypes.SendTxArgs{
			From:  fromAddress,
			To:    &toAddress,
			Value: value,
		}
		s.setupBuildTransactionMocks(args, selectedAccount)

		tx, _, err := s.manager.ValidateAndBuildTransaction(chainID, args, -1)
		s.NoError(err)
		s.Equal(tx.Gas(), expectedGas, "The gas should be estimated if not present in the original Tx")
		s.Equal(tx.GasPrice(), expectedGasPrice, "The gasPrice should be estimated if not present in the original Tx")
		s.Equal(tx.Type(), uint8(gethtypes.LegacyTxType), "The transaction type should be LegacyTxType")
	})
}

func fakeAddress() *cryptotypes.Address {
	var address cryptotypes.Address
	gofakeit.Slice(&address)
	return &address
}

func (s *TransactorSuite) TestArgsValidation() {
	args := wallettypes.SendTxArgs{
		From:  *fakeAddress(),
		To:    fakeAddress(),
		Data:  cryptotypes.HexBytes([]byte{0x01, 0x02}),
		Input: cryptotypes.HexBytes([]byte{0x02, 0x01}),
	}
	s.False(args.Valid())
	selectedAccount := generator.NewAccount(nil, nil)
	_, _, err := s.manager.SendTransactionWithChainID(1, args, -1, selectedAccount)
	s.EqualError(err, wallettypes.ErrInvalidSendTxArgs.Error())
}

func (s *TransactorSuite) TestAccountMismatch() {
	args := wallettypes.SendTxArgs{
		From: *fakeAddress(),
		To:   fakeAddress(),
	}

	var err error

	// missing account
	_, _, err = s.manager.SendTransactionWithChainID(1, args, -1, nil)
	s.EqualError(err, accsmanagement.ErrNoAccountSelected.Error())

	// mismatched accounts
	selectedAccount := generator.NewAccount(nil, nil)
	_, _, err = s.manager.SendTransactionWithChainID(1, args, -1, selectedAccount)
	s.EqualError(err, wallettypes.ErrInvalidTxSender.Error())
}

func (s *TransactorSuite) TestSendTransactionWithSignature() {
	privKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	address := crypto.PubkeyToAddress(privKey.PublicKey)

	scenarios := []struct {
		nonceFromNetwork hexutil.Uint64
		txNonce          hexutil.Uint64
		expectError      bool
	}{
		{
			nonceFromNetwork: hexutil.Uint64(0),
			txNonce:          hexutil.Uint64(0),
			expectError:      false,
		},
		{
			nonceFromNetwork: hexutil.Uint64(0),
			txNonce:          hexutil.Uint64(1),
			expectError:      true,
		},
	}

	for _, localScenario := range scenarios {
		// to satisfy gosec: C601 checks
		scenario := localScenario
		desc := fmt.Sprintf("nonceFromNetwork: %d, tx nonce: %d, expect error: %v", scenario.nonceFromNetwork, scenario.txNonce, scenario.expectError)
		s.T().Run(desc, func(t *testing.T) {
			nonce := scenario.txNonce
			from := address
			to := address
			value := (*hexutil.Big)(big.NewInt(10))
			gas := hexutil.Uint64(21000)
			gasPrice := (*hexutil.Big)(big.NewInt(2000000000))
			data := []byte{}
			chainID := big.NewInt(int64(s.nodeConfig.NetworkID))
			args := wallettypes.SendTxArgs{
				From:     from,
				To:       &to,
				Gas:      &gas,
				GasPrice: gasPrice,
				Value:    value,
				Nonce:    &nonce,
				Data:     nil,
			}

			// simulate transaction signed externally
			signer := gethtypes.NewLondonSigner(chainID)
			tx := gethtypes.NewTransaction(uint64(nonce), common.Address(to), (*big.Int)(value), uint64(gas), (*big.Int)(gasPrice), data)
			hash := signer.Hash(tx)
			sig, err := gethcrypto.Sign(hash[:], privKey)
			s.Require().NoError(err)
			txWithSig, err := tx.WithSignature(signer, sig)
			s.Require().NoError(err)
			expectedEncodedTx, err := rlp.EncodeToBytes(txWithSig)
			s.Require().NoError(err)

			s.txServiceMock.EXPECT().
				GetTransactionCount(gomock.Any(), common.Address(address), gethrpc.PendingBlockNumber).
				Return(&scenario.nonceFromNetwork, nil)

			if !scenario.expectError {
				s.txServiceMock.EXPECT().
					SendRawTransaction(gomock.Any(), hexutil.Bytes(expectedEncodedTx)).
					Return(common.Hash{}, nil)
			}

			tx, err = s.manager.BuildTransactionWithSignature(s.nodeConfig.NetworkID, args, sig)
			if scenario.expectError {
				s.Error(err)
			} else {
				s.NoError(err)

				_, err = s.manager.SendTransactionWithSignature(&args, tx)
				if scenario.expectError {
					s.Error(err)
				} else {
					s.NoError(err)
				}
			}
		})
	}
}

func (s *TransactorSuite) TestSendTransactionWithSignature_InvalidSignature() {
	args := wallettypes.SendTxArgs{}
	_, err := s.manager.BuildTransactionWithSignature(1, args, []byte{})
	s.Equal(ErrInvalidSignatureSize, err)
}

func (s *TransactorSuite) TestStoreAndTrackPendingTx() {
	s.Nil(s.manager.pendingTracker)

	// Empty tracker doesn't produce error
	err := s.manager.StoreAndTrackPendingTx(&wallettypes.SendTxArgs{}, nil)
	s.NoError(err)
}

func (s *TransactorSuite) trackPendingTx(db *sql.DB, from cryptotypes.Address, nonce uint64, age time.Duration) {
	to := common.HexToAddress("0x2")
	signer := gethtypes.NewLondonSigner(new(big.Int).SetUint64(s.nodeConfig.NetworkID))
	key, err := gethcrypto.GenerateKey()
	s.Require().NoError(err)
	tx, err := gethtypes.SignNewTx(key, signer, &gethtypes.DynamicFeeTx{
		ChainID: signer.ChainID(), Nonce: nonce, To: &to, Value: big.NewInt(1),
	})
	s.Require().NoError(err)
	s.Require().NoError(s.manager.StoreAndTrackPendingTx(&wallettypes.SendTxArgs{From: from}, tx))
	_, err = db.Exec("UPDATE pending_transactions SET timestamp = ? WHERE hash = ?", time.Now().Add(-age).Unix(), tx.Hash())
	s.Require().NoError(err)
}

func (s *TransactorSuite) setupPendingTracker() *sql.DB {
	db, err := testutils.SetupTestMemorySQLDB(walletdb.DbInitializer{})
	s.Require().NoError(err)
	statusFetcher := mock_pendingtxtracker.NewMockTxStatusFetcher(s.txServiceMockCtrl)
	statusFetcher.EXPECT().FetchTxStatus(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	tracker := pendingtxtracker.NewPendingTxTracker(db, statusFetcher, &event.Feed{}, time.Hour)
	s.manager.SetPendingTracker(tracker)
	s.T().Cleanup(func() {
		s.NoError(tracker.Stop())
		s.NoError(db.Close())
	})
	return db
}

func (s *TransactorSuite) TestNextNonce_CountsOwnPendingTransactions() {
	from := cryptotypes.HexToAddress("0x1")
	otherAccount := cryptotypes.HexToAddress("0x3")

	type pendingTx struct {
		from  cryptotypes.Address
		nonce uint64
		age   time.Duration
	}

	for _, tc := range []struct {
		name      string
		nodeNonce uint64
		pending   []pendingTx
		expected  uint64
	}{
		{name: "nothing pending", nodeNonce: 178, expected: 178},
		{name: "node does not count our pending tx", nodeNonce: 178, pending: []pendingTx{{from: from, nonce: 178}}, expected: 179},
		{name: "node counts our pending tx", nodeNonce: 179, pending: []pendingTx{{from: from, nonce: 178}}, expected: 179},
		{name: "several pending", nodeNonce: 178, pending: []pendingTx{{from: from, nonce: 178}, {from: from, nonce: 179}}, expected: 180},
		{name: "a gap is filled first", nodeNonce: 178, pending: []pendingTx{{from: from, nonce: 179}}, expected: 178},
		{name: "pending on another account", nodeNonce: 178, pending: []pendingTx{{from: otherAccount, nonce: 178}}, expected: 178},
		{name: "sent within the last hour", nodeNonce: 178, pending: []pendingTx{{from: from, nonce: 178, age: 59 * time.Minute}}, expected: 179},
		{name: "old enough to have been dropped", nodeNonce: 178, pending: []pendingTx{{from: from, nonce: 178, age: 61 * time.Minute}}, expected: 178},
		{name: "clock set back a little", nodeNonce: 178, pending: []pendingTx{{from: from, nonce: 178, age: -time.Minute}}, expected: 179},
		{name: "clock was far ahead", nodeNonce: 178, pending: []pendingTx{{from: from, nonce: 178, age: -2 * time.Hour}}, expected: 178},
	} {
		s.Run(tc.name, func() {
			db := s.setupPendingTracker()
			for _, tx := range tc.pending {
				s.trackPendingTx(db, tx.from, tx.nonce, tx.age)
			}
			nodeNonce := hexutil.Uint64(tc.nodeNonce)
			s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), common.Address(from), gethrpc.PendingBlockNumber).Return(&nodeNonce, nil)

			nonce, err := s.manager.NextNonce(context.Background(), s.manager.ethClientGetter, s.nodeConfig.NetworkID, from)
			s.Require().NoError(err)
			s.Equal(tc.expected, nonce)
		})
	}
}

func (s *TransactorSuite) TestNextNonce_AfterRejectedReplacement() {
	for _, tc := range []struct {
		name     string
		sendErr  error
		expected uint64
		taken    bool
	}{
		{name: "replacement underpriced", sendErr: errors.New("replacement transaction underpriced"), expected: 179, taken: true},
		{name: "Besu's replacement underpriced", sendErr: errors.New("Replacement transaction underpriced"), expected: 179, taken: true},
		{name: "Erigon's replacement underpriced", sendErr: errors.New("INTERNAL_ERROR: could not replace existing tx"), expected: 179, taken: true},
		{name: "old Nethermind's replacement underpriced", sendErr: errors.New("ReplacementNotAllowed"), expected: 179, taken: true},
		{name: "another error", sendErr: errors.New("insufficient funds for gas * price + value"), expected: 178},
	} {
		s.Run(tc.name, func() {
			privKey, err := crypto.GenerateKey()
			s.Require().NoError(err)
			from := crypto.PubkeyToAddress(privKey.PublicKey)
			to := common.HexToAddress("0x2")
			s.trackPendingTx(s.setupPendingTracker(), from, 178, 2*time.Hour)

			nodeNonce := hexutil.Uint64(178)
			s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), common.Address(from), gethrpc.PendingBlockNumber).Return(&nodeNonce, nil).AnyTimes()
			s.txServiceMock.EXPECT().SendRawTransaction(gomock.Any(), gomock.Any()).Return(common.Hash{}, tc.sendErr)

			signer := gethtypes.NewLondonSigner(new(big.Int).SetUint64(s.nodeConfig.NetworkID))
			tx, err := gethtypes.SignNewTx(privKey, signer, &gethtypes.DynamicFeeTx{ChainID: signer.ChainID(), Nonce: 178, To: &to, Value: big.NewInt(1)})
			s.Require().NoError(err)
			_, err = s.manager.SendTransactionWithSignature(&wallettypes.SendTxArgs{From: from}, tx)
			s.Require().ErrorContains(err, tc.sendErr.Error())
			s.Equal(tc.taken, errors.Is(err, ErrNonceTaken))

			nonce, err := s.manager.NextNonce(context.Background(), s.manager.ethClientGetter, s.nodeConfig.NetworkID, from)
			s.Require().NoError(err)
			s.Equal(tc.expected, nonce)
		})
	}
}

func (s *TransactorSuite) TestNextNonce_RefusalIsForgotten() {
	from := cryptotypes.HexToAddress("0x1")
	nodeNonce := hexutil.Uint64(178)
	s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), common.Address(from), gethrpc.PendingBlockNumber).Return(&nodeNonce, nil).AnyTimes()

	nextNonce := func(refusedAgo time.Duration) uint64 {
		s.manager.refusedNonces = map[accountNonce]time.Time{
			{s.nodeConfig.NetworkID, common.Address(from), 178}: time.Now().Add(-refusedAgo),
		}
		nonce, err := s.manager.NextNonce(context.Background(), s.manager.ethClientGetter, s.nodeConfig.NetworkID, from)
		s.Require().NoError(err)
		return nonce
	}
	s.Equal(uint64(179), nextNonce(9*time.Minute))
	s.Equal(uint64(178), nextNonce(11*time.Minute))

	s.manager.markNonceRefused(s.nodeConfig.NetworkID, from, 200)
	s.Len(s.manager.refusedNonces, 1, "expired refusals are deleted")
}

func (s *TransactorSuite) TestIsNonceFree() {
	from := cryptotypes.HexToAddress("0x1")
	db := s.setupPendingTracker()
	s.trackPendingTx(db, from, 180, 0)

	for _, tc := range []struct {
		name    string
		nonce   uint64
		node    hexutil.Uint64
		nodeErr error
		free    bool
	}{
		{name: "next", nonce: 178, node: 178, free: true},
		{name: "after an approval built with it", nonce: 179, node: 178, free: true},
		{name: "mined", nonce: 178, node: 179},
		{name: "our pending", nonce: 180, node: 178},
		{name: "node doesn't answer", nonce: 178, nodeErr: errors.New("timeout"), free: true},
		{name: "our pending, node doesn't answer", nonce: 180, nodeErr: errors.New("timeout")},
	} {
		s.Run(tc.name, func() {
			s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), common.Address(from), gethrpc.PendingBlockNumber).Return(&tc.node, tc.nodeErr)
			free, err := s.manager.IsNonceFree(s.nodeConfig.NetworkID, from, tc.nonce)
			s.Require().NoError(err)
			s.Equal(tc.free, free)
		})
	}
}

func (s *TransactorSuite) TestNextNonceAfter() {
	from := cryptotypes.HexToAddress("0x1")
	db := s.setupPendingTracker()
	s.trackPendingTx(db, from, 179, 0)

	for used, expected := range map[uint64]uint64{176: 177, 177: 178, 178: 180, 179: 180, math.MaxUint64: 0} {
		nonce, err := s.manager.NextNonceAfter(s.nodeConfig.NetworkID, from, used)
		s.Require().NoError(err)
		s.Equal(expected, nonce, "after %d", used)
	}
}

func (s *TransactorSuite) TestSendTransactionWithSignature_AlreadyKnown() {
	for _, tc := range []struct {
		message string
		sent    bool
	}{
		{message: "a.error: context deadline exceeded, b.error: already known", sent: true},
		{message: "Known transaction", sent: true},
		{message: "AlreadyKnown", sent: true},
		{message: "known transaction. transaction with hash 0x1 is already in the system", sent: true},
		{message: "a.error: replacement transaction underpriced, b.error: already known", sent: true},
		{message: "unknown transaction type"},
		{message: "context deadline exceeded"},
	} {
		s.Run(tc.message, func() {
			privKey, err := crypto.GenerateKey()
			s.Require().NoError(err)
			from := crypto.PubkeyToAddress(privKey.PublicKey)
			to := common.HexToAddress("0x2")
			s.setupPendingTracker()

			nodeNonce := hexutil.Uint64(178)
			s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), common.Address(from), gethrpc.PendingBlockNumber).Return(&nodeNonce, nil).AnyTimes()
			s.txServiceMock.EXPECT().SendRawTransaction(gomock.Any(), gomock.Any()).Return(common.Hash{}, errors.New(tc.message))

			signer := gethtypes.NewLondonSigner(new(big.Int).SetUint64(s.nodeConfig.NetworkID))
			tx, err := gethtypes.SignNewTx(privKey, signer, &gethtypes.DynamicFeeTx{ChainID: signer.ChainID(), Nonce: 178, To: &to, Value: big.NewInt(1)})
			s.Require().NoError(err)
			hash, err := s.manager.SendTransactionWithSignature(&wallettypes.SendTxArgs{From: from}, tx)

			expected := uint64(178)
			if tc.sent {
				s.Require().NoError(err)
				s.Equal(cryptotypes.Hash(tx.Hash()), hash)
				expected = 179
			} else {
				s.Require().ErrorContains(err, tc.message)
			}
			nonce, err := s.manager.NextNonce(context.Background(), s.manager.ethClientGetter, s.nodeConfig.NetworkID, from)
			s.Require().NoError(err)
			s.Equal(expected, nonce)
		})
	}
}

func (s *TransactorSuite) TestNextNonce_OldTransactionsBehindARefusedOne() {
	from := cryptotypes.HexToAddress("0x1")
	db := s.setupPendingTracker()
	s.trackPendingTx(db, from, 178, 3*time.Hour)
	s.trackPendingTx(db, from, 179, 2*time.Hour)

	nextNonce := func(nodeNonce uint64) uint64 {
		node := hexutil.Uint64(nodeNonce)
		s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), common.Address(from), gethrpc.PendingBlockNumber).Return(&node, nil)
		nonce, err := s.manager.NextNonce(context.Background(), s.manager.ethClientGetter, s.nodeConfig.NetworkID, from)
		s.Require().NoError(err)
		return nonce
	}

	s.Equal(uint64(178), nextNonce(178))
	s.manager.markNonceRefused(s.nodeConfig.NetworkID, from, 178)
	s.Equal(uint64(179), nextNonce(178), "179 may have been dropped")
	s.manager.markNonceRefused(s.nodeConfig.NetworkID, from, 179)
	s.Equal(uint64(180), nextNonce(178))
}

func (s *TransactorSuite) TestBuildTransactionWithSignature_NonceWithOwnPending() {
	privKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	from := crypto.PubkeyToAddress(privKey.PublicKey)
	to := cryptotypes.HexToAddress("0x2")
	db := s.setupPendingTracker()
	s.trackPendingTx(db, from, 178, 2*time.Hour)
	s.trackPendingTx(db, from, 179, 0)
	s.manager.refusedNonces[accountNonce{s.nodeConfig.NetworkID, common.Address(from), 180}] = time.Now().Add(-time.Hour)

	nodeNonce := hexutil.Uint64(178)
	s.txServiceMock.EXPECT().GetTransactionCount(gomock.Any(), common.Address(from), gethrpc.PendingBlockNumber).Return(&nodeNonce, nil).AnyTimes()

	// 181 was handed out before 178 and the refusal of 180 got old
	for nonce, valid := range map[uint64]bool{177: false, 178: true, 180: true, 181: true, 182: false} {
		s.Run(fmt.Sprintf("nonce %d", nonce), func() {
			txNonce, gas := hexutil.Uint64(nonce), hexutil.Uint64(21000)
			_, err := s.manager.BuildTransactionWithSignature(s.nodeConfig.NetworkID, wallettypes.SendTxArgs{
				From: from, To: &to, Gas: &gas, GasPrice: testGasPrice, Value: testGasPrice, Nonce: &txNonce,
			}, make([]byte, ValidSignatureSize))
			var badNonce *ErrBadNonce
			s.Equal(!valid, errors.As(err, &badNonce), "unexpected result: %v", err)
		})
	}
}

func (s *TransactorSuite) TestEstimateTransactionGas() {
	chainID := s.nodeConfig.NetworkID
	from := cryptotypes.HexToAddress("0x1")
	to := cryptotypes.HexToAddress("0x2")
	value := (*hexutil.Big)(big.NewInt(5))
	input := cryptotypes.HexBytes{0xab, 0xcd}

	s.Run("call: from, to, value and input reach the node", func() {
		s.txServiceMock.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, args fake.CallArgs) (hexutil.Uint64, error) {
				s.Require().Equal(common.Address(from), args.From)
				s.Require().NotNil(args.To)
				s.Require().Equal(common.Address(to), *args.To)
				s.Require().Equal(big.NewInt(5), args.Value.ToInt())
				s.Require().Equal(hexutil.Bytes{0xab, 0xcd}, args.Data)
				return hexutil.Uint64(204600), nil
			})
		gas, err := s.manager.EstimateTransactionGas(chainID, wallettypes.SendTxArgs{From: from, To: &to, Value: value, Data: input})
		s.Require().NoError(err)
		s.Require().Equal(uint64(204600), gas)
	})

	s.Run("legacy fee reaches the node", func() {
		s.txServiceMock.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, args fake.CallArgs) (hexutil.Uint64, error) {
				s.Require().Equal(big.NewInt(1_000_000_000), args.GasPrice.ToInt())
				s.Require().Nil(args.MaxFeePerGas)
				s.Require().Nil(args.MaxPriorityFeePerGas)
				return hexutil.Uint64(21000), nil
			})
		_, err := s.manager.EstimateTransactionGas(chainID, wallettypes.SendTxArgs{From: from, To: &to,
			GasPrice: (*hexutil.Big)(big.NewInt(1_000_000_000))})
		s.Require().NoError(err)
	})

	s.Run("EIP-1559 fees reach the node", func() {
		s.txServiceMock.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, args fake.CallArgs) (hexutil.Uint64, error) {
				s.Require().Equal(big.NewInt(30_000_000_000), args.MaxFeePerGas.ToInt())
				s.Require().Equal(big.NewInt(2_000_000_000), args.MaxPriorityFeePerGas.ToInt())
				s.Require().Zero(args.GasPrice.ToInt().Sign())
				return hexutil.Uint64(21000), nil
			})
		_, err := s.manager.EstimateTransactionGas(chainID, wallettypes.SendTxArgs{From: from, To: &to,
			MaxFeePerGas:         (*hexutil.Big)(big.NewInt(30_000_000_000)),
			MaxPriorityFeePerGas: (*hexutil.Big)(big.NewInt(2_000_000_000))})
		s.Require().NoError(err)
	})

	s.Run("no to: estimated as a contract deployment", func() {
		s.txServiceMock.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).DoAndReturn(
			func(_ context.Context, args fake.CallArgs) (hexutil.Uint64, error) {
				s.Require().Nil(args.To)
				return hexutil.Uint64(1_500_000), nil
			})
		gas, err := s.manager.EstimateTransactionGas(chainID, wallettypes.SendTxArgs{From: from, Input: input})
		s.Require().NoError(err)
		s.Require().Equal(uint64(1_500_000), gas)
	})
}

func (s *TransactorSuite) TestSendTransactionWithSignature_SeveralProviders() {
	refused := errors.New("replacement transaction underpriced")
	for _, tc := range []struct {
		name          string
		first, second error
		taken         bool
	}{
		{name: "both refused", first: refused, second: refused, taken: true},
		{name: "the first may have accepted it", first: errors.New("context deadline exceeded"), second: refused},
		{name: "the second may have accepted it", first: refused, second: errors.New("context deadline exceeded")},
		{name: "the second failed with a server error", first: refused, second: gethrpc.HTTPError{StatusCode: 502}},
		{name: "the first wasn't asked", first: hystrix.ErrCircuitOpen, second: refused, taken: true},
		{name: "the first has no capacity", first: hystrix.ErrMaxConcurrency, second: refused, taken: true},
		{name: "the first is over our request limit", first: rpclimiter.ErrRequestsOverLimit, second: refused, taken: true},
		{name: "the first is rate-limited", first: gethrpc.HTTPError{StatusCode: 429}, second: refused, taken: true},
		{name: "the first needs authorization", first: gethrpc.HTTPError{StatusCode: 401}, second: refused, taken: true},
		{name: "the first is forbidden", first: gethrpc.HTTPError{StatusCode: 403}, second: refused, taken: true},
		{name: "the first refused the connection", first: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, second: refused, taken: true},
		{name: "the first dropped the connection", first: &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.ECONNRESET)}, second: refused},
		{name: "the first can't be reached in time", first: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, second: refused, taken: true},
		{name: "the first wasn't found", first: &net.OpError{Op: "dial", Err: &net.DNSError{Err: "no such host"}}, second: refused, taken: true},
		{name: "the first is ahead", first: errors.New("nonce too low"), second: refused, taken: true},
		{name: "none refused", first: errors.New("nonce too low"), second: hystrix.ErrCircuitOpen},
	} {
		s.Run(tc.name, func() {
			provider := func(name string, err error) ethclient.RPSLimitedEthClientInterface {
				client := mock_ethclient.NewMockRPSLimitedEthClientInterface(s.txServiceMockCtrl)
				client.EXPECT().GetCircuitName().Return(s.T().Name() + name).AnyTimes()
				client.EXPECT().GetProviderName().Return(name).AnyTimes()
				client.EXPECT().ExecuteWithRPSLimit(gomock.Any(), gomock.Any()).Return(nil, err)
				return client
			}
			providers := []ethclient.RPSLimitedEthClientInterface{provider("a", tc.first), provider("b", tc.second)}
			ethClientGetter := mock_rpcclient.NewMockEthClientGetter(s.txServiceMockCtrl)
			ethClientGetter.EXPECT().EthClient(gomock.Any()).Return(chain.NewClient(providers, s.nodeConfig.NetworkID, nil), nil).AnyTimes()
			s.manager = NewTransactor()
			s.manager.SetEthClientGetter(ethClientGetter, time.Second)

			to := common.HexToAddress("0x2")
			tx := gethtypes.NewTx(&gethtypes.DynamicFeeTx{ChainID: new(big.Int).SetUint64(s.nodeConfig.NetworkID), Nonce: 178, To: &to})
			_, err := s.manager.SendTransactionWithSignature(&wallettypes.SendTxArgs{}, tx)
			s.Require().ErrorContains(err, tc.first.Error())
			s.Require().ErrorContains(err, tc.second.Error())
			s.Equal(tc.taken, errors.Is(err, ErrNonceTaken))
			s.Equal(tc.taken, len(s.manager.refusedNonces) == 1)
		})
	}
}
