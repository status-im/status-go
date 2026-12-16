package pathprocessor

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/contracts/registrar"
	"github.com/status-im/status-go/internal/contracts/snt"
	mock_ethclient "github.com/status-im/status-go/internal/rpc/chain/ethclient/mock/client/ethclient"
	mock_rpcclient "github.com/status-im/status-go/internal/rpc/mock/client"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/ens/ensresolver"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
)

// fakeEnsResolver satisfies ensResolverIface for tests.
type fakeEnsResolver struct {
	registrarAddress common.Address
	registrarErr     error
	resolverAddress  *common.Address
	resolverErr      error
	linkTarget       *ensresolver.LinkTarget
}

func (f *fakeEnsResolver) GetRegistrarAddress(_ context.Context, _ uint64) (common.Address, error) {
	return f.registrarAddress, f.registrarErr
}

func (f *fakeEnsResolver) Resolver(_ context.Context, _ uint64, _ string) (*common.Address, error) {
	return f.resolverAddress, f.resolverErr
}

func (f *fakeEnsResolver) LinkTarget(_ context.Context, _ uint64, _ string) (*ensresolver.LinkTarget, error) {
	return f.linkTarget, f.resolverErr
}

func TestENSReleaseProcessor_EstimateGas(t *testing.T) {
	registrarAddress := common.HexToAddress("0x0000000000000000000000000000000000000E15")
	params := ProcessorInputParams{
		FromChain: &mainnet,
		FromAddr:  testFromAddr,
		Username:  "myname.stateofus.eth",
	}

	t.Run("estimates against the registrar contract", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockRPCClient := mock_rpcclient.NewMockClientInterface(ctrl)
		mockEthClient := mock_ethclient.NewMockEthClientInterface(ctrl)
		processor := NewENSReleaseProcessor(mockRPCClient, nil, nil)
		processor.ensResolver = &fakeEnsResolver{registrarAddress: registrarAddress}

		input, err := processor.PackTxInputData(params)
		require.NoError(t, err)
		require.NotEmpty(t, input)

		mockRPCClient.EXPECT().EthClient(walletCommon.EthereumMainnet).Return(mockEthClient, nil)
		mockEthClient.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, msg ethereum.CallMsg) (uint64, error) {
				assert.Equal(t, &registrarAddress, msg.To)
				assert.Equal(t, input, msg.Data)
				return uint64(60000), nil
			})

		estimation, err := processor.EstimateGas(params, input)
		require.NoError(t, err)
		assert.Equal(t, uint64(60000), estimation)
	})

	t.Run("resolver error is propagated", func(t *testing.T) {
		processor := NewENSReleaseProcessor(nil, nil, nil)
		processor.ensResolver = &fakeEnsResolver{registrarErr: errors.New("registrar not found")}

		_, err := processor.EstimateGas(params, []byte{})
		assert.Error(t, err)
	})

	t.Run("eth client getter error is propagated", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockRPCClient := mock_rpcclient.NewMockClientInterface(ctrl)
		processor := NewENSReleaseProcessor(mockRPCClient, nil, nil)
		processor.ensResolver = &fakeEnsResolver{registrarAddress: registrarAddress}

		mockRPCClient.EXPECT().EthClient(walletCommon.EthereumMainnet).Return(nil, errors.New("no client"))

		_, err := processor.EstimateGas(params, []byte{})
		assert.Error(t, err)
	})
}

func TestENSPublicKeyProcessor_EstimateGas(t *testing.T) {
	resolverAddress := common.HexToAddress("0x0000000000000000000000000000000000000E20")
	params := ProcessorInputParams{
		FromChain: &mainnet,
		FromAddr:  testFromAddr,
		Username:  "myname.eth",
		PublicKey: "0x0468c2095d750b905f1e6482190748db0b8695dd840b0a6ce4040ca7dea9dae406e379dffb98963e540582ac48b9368a37ad66d9adfcd2993f9958097efe1be6bc",
	}

	t.Run("estimates against the resolver contract", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockRPCClient := mock_rpcclient.NewMockClientInterface(ctrl)
		mockEthClient := mock_ethclient.NewMockEthClientInterface(ctrl)
		processor := NewENSPublicKeyProcessor(mockRPCClient, nil, nil)
		processor.ensResolver = &fakeEnsResolver{
			resolverAddress: &resolverAddress,
			linkTarget:      &ensresolver.LinkTarget{Resolver: resolverAddress, Kind: ensresolver.ResolverKindPermissioned},
		}

		input, err := processor.PackTxInputData(params)
		require.NoError(t, err)
		require.NotEmpty(t, input)

		mockRPCClient.EXPECT().EthClient(walletCommon.EthereumMainnet).Return(mockEthClient, nil)
		mockEthClient.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, msg ethereum.CallMsg) (uint64, error) {
				assert.Equal(t, &resolverAddress, msg.To)
				return uint64(70000), nil
			})

		estimation, err := processor.EstimateGas(params, input)
		require.NoError(t, err)
		assert.Equal(t, uint64(70000), estimation)
	})

	t.Run("unsupported resolver is an error", func(t *testing.T) {
		processor := NewENSPublicKeyProcessor(nil, nil, nil)
		processor.ensResolver = &fakeEnsResolver{linkTarget: &ensresolver.LinkTarget{Resolver: resolverAddress}}

		_, err := processor.PackTxInputData(params)
		require.ErrorContains(t, err, ensresolver.ErrUnsupportedResolver.Error())
	})

	t.Run("zero resolver address is an error", func(t *testing.T) {
		zeroAddress := walletCommon.ZeroAddress()
		processor := NewENSPublicKeyProcessor(nil, nil, nil)
		processor.ensResolver = &fakeEnsResolver{resolverAddress: &zeroAddress}

		_, err := processor.EstimateGas(params, []byte{})
		assert.Error(t, err)
	})

	t.Run("resolver error is propagated", func(t *testing.T) {
		processor := NewENSPublicKeyProcessor(nil, nil, nil)
		processor.ensResolver = &fakeEnsResolver{resolverErr: errors.New("resolver lookup failed")}

		_, err := processor.EstimateGas(params, []byte{})
		assert.Error(t, err)
	})
}

func TestENSRegisterProcessor_PackTxInputData_RegistersLabelWithoutStatusDomain(t *testing.T) {
	registrarAddress := common.HexToAddress("0x0000000000000000000000000000000000000E15")
	price := big.NewInt(10)

	sntABI, err := abi.JSON(strings.NewReader(snt.SNTABI))
	require.NoError(t, err)
	registrarABI, err := abi.JSON(strings.NewReader(registrar.UsernameRegistrarABI))
	require.NoError(t, err)
	encodedPrice, err := registrarABI.Methods["getPrice"].Outputs.Pack(price)
	require.NoError(t, err)

	for _, username := range []string{"myname", "myname.stateofus.eth"} {
		t.Run(username, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockRPCClient := mock_rpcclient.NewMockClientInterface(ctrl)
			mockEthClient := mock_ethclient.NewMockEthClientInterface(ctrl)
			processor := NewENSRegisterProcessor(mockRPCClient, nil, nil)
			processor.ensResolver = &fakeEnsResolver{registrarAddress: registrarAddress}

			mockRPCClient.EXPECT().EthClient(walletCommon.EthereumMainnet).Return(mockEthClient, nil)
			mockEthClient.EXPECT().CallContract(gomock.Any(), gomock.Any(), gomock.Any()).Return(encodedPrice, nil)

			input, err := processor.PackTxInputData(ProcessorInputParams{
				FromChain: &mainnet,
				FromAddr:  testFromAddr,
				Username:  username,
				PublicKey: "0x04bb2024ce5d72e45d4a4f8589ae657ef9745855006996115a23a1af88d5708fbd652d0bc616376bf90a87f7d4e3ca73043f3746e017119a3f36cbf711b8c0dd25",
			})
			require.NoError(t, err)

			approveAndCallArgs, err := sntABI.Methods["approveAndCall"].Inputs.Unpack(input[4:])
			require.NoError(t, err)
			extraData := approveAndCallArgs[2].([]byte)
			registerArgs, err := registrarABI.Methods["register"].Inputs.Unpack(extraData[4:])
			require.NoError(t, err)

			assert.Equal(t, walletCommon.UsernameToLabel("myname"), registerArgs[0].([32]byte))
		})
	}
}

func TestENSRegisterProcessor_EstimateGas(t *testing.T) {
	params := ProcessorInputParams{
		FromChain: &mainnet,
		FromAddr:  testFromAddr,
		Username:  "myname.stateofus.eth",
	}

	t.Run("estimates against the SNT contract", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockRPCClient := mock_rpcclient.NewMockClientInterface(ctrl)
		mockEthClient := mock_ethclient.NewMockEthClientInterface(ctrl)
		processor := NewENSRegisterProcessor(mockRPCClient, nil, nil)

		// On mainnet the contract address resolves statically from the SNT tables, no resolver needed.
		mockRPCClient.EXPECT().EthClient(walletCommon.EthereumMainnet).Return(mockEthClient, nil)
		mockEthClient.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).Return(uint64(90000), nil)

		estimation, err := processor.EstimateGas(params, []byte{0x01})
		require.NoError(t, err)
		assert.Equal(t, uint64(90000), estimation)
	})

	t.Run("estimation error is propagated", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockRPCClient := mock_rpcclient.NewMockClientInterface(ctrl)
		mockEthClient := mock_ethclient.NewMockEthClientInterface(ctrl)
		processor := NewENSRegisterProcessor(mockRPCClient, nil, nil)

		mockRPCClient.EXPECT().EthClient(walletCommon.EthereumMainnet).Return(mockEthClient, nil)
		mockEthClient.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).Return(uint64(0), errors.New("estimation failed"))

		_, err := processor.EstimateGas(params, []byte{0x01})
		assert.Error(t, err)
	})
}

func TestENSProcessorsAvailableOnSameChains(t *testing.T) {
	processors := []PathProcessor{
		NewENSRegisterProcessor(nil, nil, nil),
		NewENSReleaseProcessor(nil, nil, nil),
		NewENSPublicKeyProcessor(nil, nil, nil),
	}
	for _, chainID := range []uint64{walletCommon.EthereumMainnet, walletCommon.EthereumSepolia, walletCommon.AnvilMainnet} {
		for _, processor := range processors {
			available, err := processor.AvailableFor(ProcessorInputParams{FromChain: &params.Network{ChainID: chainID}})
			require.NoError(t, err)
			assert.True(t, available, "%s on chain %d", processor.Name(), chainID)
		}
	}
}
