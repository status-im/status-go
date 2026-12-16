package ensresolver

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethcrypto "github.com/ethereum/go-ethereum/crypto"

	"github.com/status-im/status-go/internal/contracts/universalresolver"
	"github.com/status-im/status-go/pkg/multiformat"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
)

var (
	testChatKey   = "0x04" + testPubkeyX.Hex()[2:] + testPubkeyY.Hex()[2:]
	otherChatKey  = hexutil.Encode(gethcrypto.FromECDSAPub(&otherKey().PublicKey))
	testResolver  = common.HexToAddress("0x2222222222222222222222222222222222222222")
	errNoResponse = errors.New("connection refused")
)

func otherKey() *ecdsa.PrivateKey {
	key, err := gethcrypto.HexToECDSA("59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d")
	if err != nil {
		panic(err)
	}
	return key
}

func compressed(t *testing.T, chatKey string) string {
	key, err := multiformat.SerializeLegacyKey(chatKey)
	require.NoError(t, err)
	return key
}

func foundResolver(resolverAddr common.Address, offset int64) func([]byte) (common.Address, int64, error) {
	return func([]byte) (common.Address, int64, error) {
		return resolverAddr, offset, nil
	}
}

func (f *fakeChain) answerFindResolver(data []byte) ([]byte, error) {
	if f.findResolver == nil {
		return nil, errUnreachableName
	}
	method := universalResolverABI(nil).Methods["findResolver"]
	args, err := method.Inputs.Unpack(data[4:])
	if err != nil {
		return nil, err
	}
	resolverAddr, offset, err := f.findResolver(args[0].([]byte))
	if err != nil {
		return nil, err
	}
	return method.Outputs.Pack(resolverAddr, [32]byte{}, big.NewInt(offset))
}

// fakeResolver answers supportsInterface and accepts writes only from its writers.
type fakeResolver struct {
	interfaces map[[4]byte]bool
	writers    map[common.Address]bool
	writes     int
	writeErr   error
}

func (r *fakeResolver) answer(call ethereum.CallMsg) ([]byte, error) {
	supportsInterface := nodeResolverMethods.Methods["supportsInterface"]
	if bytes.HasPrefix(call.Data, supportsInterface.ID) {
		args, err := supportsInterface.Inputs.Unpack(call.Data[4:])
		if err != nil {
			return nil, err
		}
		return supportsInterface.Outputs.Pack(r.interfaces[args[0].([4]byte)])
	}
	r.writes++
	if r.writeErr != nil {
		return nil, r.writeErr
	}
	if r.writers[call.From] {
		return nil, nil
	}
	return nil, errUnreachableName
}

// records answers Universal Resolver reads of the text and pubkey records; a nil
// record reverts like a resolver without that profile.
func records(t *testing.T, text *string, pubkey *[2][32]byte) func([]byte) ([]byte, error) {
	return func(data []byte) ([]byte, error) {
		ur := universalResolverABI(t)
		args, err := ur.Methods["resolve"].Inputs.Unpack(data[4:])
		require.NoError(t, err)
		inner := args[1].([]byte)

		var record []byte
		switch {
		case bytes.HasPrefix(inner, ensRecordMethods.Methods["text"].ID) && text != nil:
			record, err = ensRecordMethods.Methods["text"].Outputs.Pack(*text)
		case bytes.HasPrefix(inner, ensRecordMethods.Methods["pubkey"].ID) && pubkey != nil:
			record, err = ensRecordMethods.Methods["pubkey"].Outputs.Pack(pubkey[0], pubkey[1])
		default:
			return nil, errUnreachableName
		}
		require.NoError(t, err)
		return ur.Methods["resolve"].Outputs.Pack(record, testResolver)
	}
}

func ptr[T any](v T) *T {
	return &v
}

func TestParseChatKey(t *testing.T) {
	zKey := compressed(t, testChatKey)
	for _, value := range []string{
		zKey,
		testChatKey,
		"0X04" + testChatKey[4:],
		" " + zKey + " ",
		"https://status.app/u/CwSACgcKBWFsaWNlAw==#" + zKey,
	} {
		require.Equal(t, testChatKey, ParseChatKey(value), value)
	}
	for _, value := range []string{"", "alice", "zQ3notakey", "0x04abcd", testChatKey[:len(testChatKey)-2], testChatKey + "zz", testChatKey + "<script>", testChatKey + "00"} {
		require.Empty(t, ParseChatKey(value), value)
	}
}

func TestPublicKeyOfPrefersTextRecord(t *testing.T) {
	chain := &fakeChain{universalResolver: records(t, ptr(compressed(t, otherChatKey)), &[2][32]byte{testPubkeyX, testPubkeyY})}

	chatKey, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.eth")
	require.NoError(t, err)
	require.Equal(t, otherChatKey, chatKey)
}

func TestPublicKeyOfFallsBackToPubkeyRecord(t *testing.T) {
	for name, text := range map[string]*string{"no text profile": nil, "empty text": ptr(""), "not a key": ptr("hello")} {
		chain := &fakeChain{universalResolver: records(t, text, &[2][32]byte{testPubkeyX, testPubkeyY})}

		chatKey, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.eth")
		require.NoError(t, err, name)
		require.Equal(t, testChatKey, chatKey, name)
	}
}

func TestPublicKeyOfNameWithoutRecordsIsEmpty(t *testing.T) {
	chain := &fakeChain{universalResolver: records(t, nil, nil)}

	chatKey, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.eth")
	require.NoError(t, err)
	require.Empty(t, chatKey)
}

func TestPublicKeyOfFailsWhenChainIsUnreachable(t *testing.T) {
	chain := &fakeChain{universalResolver: func([]byte) ([]byte, error) { return nil, errNoResponse }}

	_, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.eth")
	require.ErrorIs(t, err, errNoResponse)
}

func linkTargetOf(t *testing.T, interfaces ...[4]byte) *LinkTarget {
	supported := map[[4]byte]bool{}
	for _, id := range interfaces {
		supported[id] = true
	}
	chain := &fakeChain{
		universalResolver: records(t, nil, nil),
		findResolver:      foundResolver(testResolver, 0),
		resolvers:         map[common.Address]*fakeResolver{testResolver: {interfaces: supported}},
	}
	target, err := newTestResolver(chain).LinkTarget(context.Background(), testChainID, "alice.eth")
	require.NoError(t, err)
	require.Equal(t, testResolver, target.Resolver)
	return target
}

func TestLinkTargetKinds(t *testing.T) {
	require.Equal(t, ResolverKindPermissioned, linkTargetOf(t, permissionedResolverInterfaceID).Kind)
	imulticallable := [4]byte(new(big.Int).Xor(
		new(big.Int).SetBytes(gethcrypto.Keccak256([]byte("multicall(bytes[])"))[:4]),
		new(big.Int).SetBytes(gethcrypto.Keccak256([]byte("multicallWithNodeCheck(bytes32,bytes[])"))[:4]),
	).FillBytes(make([]byte, 4)))
	require.Equal(t, [4]byte{0x4f, 0xbf, 0x04, 0x33}, imulticallable)
	require.True(t, linkTargetOf(t, pubkeyInterfaceID, textInterfaceID, imulticallable).Multicall)
	for _, multicall := range multicallInterfaceIDs {
		require.Equal(t, &LinkTarget{Resolver: testResolver, Kind: ResolverKindNode, Pubkey: true, Text: true, Multicall: true},
			linkTargetOf(t, pubkeyInterfaceID, textInterfaceID, multicall))
	}
	require.Equal(t, &LinkTarget{Resolver: testResolver, Kind: ResolverKindNode, Pubkey: true, Text: true},
		linkTargetOf(t, pubkeyInterfaceID, textInterfaceID))
	require.Equal(t, &LinkTarget{Resolver: testResolver, Kind: ResolverKindNode, Pubkey: true}, linkTargetOf(t, pubkeyInterfaceID))
	require.Equal(t, ResolverKindUnsupported, linkTargetOf(t, multicallInterfaceIDs[0]).Kind)
	require.Equal(t, ResolverKindUnsupported, linkTargetOf(t).Kind)
}

func TestLinkCalldataForPermissionedResolverSetsTextByName(t *testing.T) {
	data, err := LinkCalldata(&LinkTarget{Kind: ResolverKindPermissioned}, "alice.eth", testChatKey)
	require.NoError(t, err)

	method := permissionedResolverMethods.Methods["setText"]
	require.Equal(t, method.ID, data[:4])
	args, err := method.Inputs.Unpack(data[4:])
	require.NoError(t, err)
	require.Equal(t, []interface{}{universalresolver.DNSEncode("alice.eth"), AppStatusTextKey, compressed(t, testChatKey)}, args)
}

func TestLinkCalldataForNodeResolverWritesBothRecordsInOneCall(t *testing.T) {
	data, err := LinkCalldata(&LinkTarget{Kind: ResolverKindNode, Pubkey: true, Text: true, Multicall: true}, "alice.eth", testChatKey)
	require.NoError(t, err)

	multicall := nodeResolverMethods.Methods["multicall"]
	require.Equal(t, multicall.ID, data[:4])
	args, err := multicall.Inputs.Unpack(data[4:])
	require.NoError(t, err)
	calls := args[0].([][]byte)
	require.Len(t, calls, 2)

	node := [32]byte(walletCommon.NameHash("alice.eth"))
	setPubkey, err := nodeResolverMethods.Pack("setPubkey", node, [32]byte(testPubkeyX), [32]byte(testPubkeyY))
	require.NoError(t, err)
	setText, err := nodeResolverMethods.Pack("setText", node, AppStatusTextKey, compressed(t, testChatKey))
	require.NoError(t, err)
	require.Equal(t, [][]byte{setPubkey, setText}, calls)
}

func TestLinkCalldataWithoutMulticallKeepsPubkeyRecord(t *testing.T) {
	data, err := LinkCalldata(&LinkTarget{Kind: ResolverKindNode, Pubkey: true, Text: true}, "alice.eth", testChatKey)
	require.NoError(t, err)
	require.Equal(t, nodeResolverMethods.Methods["setPubkey"].ID, data[:4])
}

func TestLinkTargetWithoutMulticallNotesTextRecordInUse(t *testing.T) {
	chain := &fakeChain{
		universalResolver: records(t, ptr(compressed(t, otherChatKey)), nil),
		findResolver:      foundResolver(testResolver, 0),
		resolvers: map[common.Address]*fakeResolver{testResolver: {
			interfaces: map[[4]byte]bool{pubkeyInterfaceID: true, textInterfaceID: true},
		}},
	}
	target, err := newTestResolver(chain).LinkTarget(context.Background(), testChainID, "alice.eth")
	require.NoError(t, err)
	require.True(t, target.TextInUse)
}

// Without multicall one transaction writes one record: the text record, which
// reads prefer, so the pubkey record keeps the previous key.
func TestLinkCalldataWithoutMulticallOverwritesTextRecordInUse(t *testing.T) {
	data, err := LinkCalldata(&LinkTarget{Kind: ResolverKindNode, Pubkey: true, Text: true, TextInUse: true}, "alice.eth", testChatKey)
	require.NoError(t, err)
	require.Equal(t, nodeResolverMethods.Methods["setText"].ID, data[:4])
}

func TestPublicKeyOfFallsBackToPubkeyWhenTextAnswerIsUndecodable(t *testing.T) {
	chain := &fakeChain{universalResolver: func(data []byte) ([]byte, error) {
		ur := universalResolverABI(t)
		args, err := ur.Methods["resolve"].Inputs.Unpack(data[4:])
		require.NoError(t, err)
		if bytes.HasPrefix(args[1].([]byte), ensRecordMethods.Methods["text"].ID) {
			return ur.Methods["resolve"].Outputs.Pack([]byte{}, testResolver)
		}
		return records(t, nil, &[2][32]byte{testPubkeyX, testPubkeyY})(data)
	}}

	chatKey, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.eth")
	require.NoError(t, err)
	require.Equal(t, testChatKey, chatKey)
}

// rpcError is an error answered by a JSON-RPC node.
type rpcError struct {
	code    int
	message string
}

func (e rpcError) Error() string          { return e.message }
func (e rpcError) ErrorCode() int         { return e.code }
func (e rpcError) ErrorData() interface{} { return "0x" }

func TestIsRevertOnlyCountsChainAnswers(t *testing.T) {
	for _, err := range []error{
		rpcError{3, "execution reverted: custom error"},
		rpcError{-32000, "invalid opcode: INVALID"},
		rpcError{-32000, "stack underflow (0 <=> 2)"},
		rpcError{-32000, "stack limit reached 1024 (1023)"},
		fmt.Errorf("provider: %w", rpcError{3, "reverted"}),
		fmt.Errorf("a.error: %w, b.error: %w", rpcError{3, "execution reverted"}, rpcError{3, "execution reverted"}),
		errUnreachableName,
	} {
		require.True(t, isRevert(err), err.Error())
	}
	for _, err := range []error{
		nil,
		rpcError{-32005, "limit exceeded"},
		rpcError{-32603, "internal error"},
		rpcError{-32000, "header not found"},
		rpcError{-32000, "invalid opcode: PUSH0"},
		rpcError{-32000, "invalid opcode: opcode 0x5f not defined"},
		fmt.Errorf("a.error: %w, b.error: %w", rpcError{-32005, "limit exceeded"}, errNoResponse),
		fmt.Errorf("provider: %w", rpcError{429, "too many requests"}),
		errNoResponse,
	} {
		require.False(t, isRevert(err), fmt.Sprint(err))
	}
}

func TestStatusUsernameKeepsRegistryFailure(t *testing.T) {
	chain := &fakeChain{
		universalResolver: unreachable,
		registryErr:       rpcError{-32005, "limit exceeded"},
	}
	_, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.stateofus.eth")
	require.Error(t, err)
	require.False(t, isRevert(err))
}

func TestPublicKeyOfStatusUsernameWithoutResolverCodeIsEmpty(t *testing.T) {
	eoa := common.HexToAddress("0x9999999999999999999999999999999999999999")
	chain := &fakeChain{
		universalResolver: unreachable,
		registryResolvers: map[common.Hash]common.Address{walletCommon.NameHash("alice.stateofus.eth"): eoa},
		resolvers:         map[common.Address]*fakeResolver{eoa: {writers: map[common.Address]bool{{}: true}}},
	}
	chatKey, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.stateofus.eth")
	require.NoError(t, err)
	require.Empty(t, chatKey)
}

func TestV2NameWithoutResolverHasNoOwnResolver(t *testing.T) {
	chain := v2NameChain(t, nil, ownerAccount)
	chain.findResolver = foundResolver(common.Address{}, 0)
	chain.registryResolvers = map[common.Hash]common.Address{walletCommon.NameHash("alice.eth"): testPublicResolver}
	_, err := newTestResolver(chain).LinkTarget(context.Background(), testChainID, "alice.eth")
	require.ErrorIs(t, err, ErrNoOwnResolver)
}

func TestPublicKeyOfFailsWhenProviderAnswersWithAnError(t *testing.T) {
	chain := &fakeChain{universalResolver: func([]byte) ([]byte, error) { return nil, rpcError{-32005, "limit exceeded"} }}

	_, err := newTestResolver(chain).PublicKeyOf(context.Background(), testChainID, "alice.eth")
	require.Error(t, err)
}

func TestLinkCalldataForTextOnlyNodeResolverSetsText(t *testing.T) {
	data, err := LinkCalldata(&LinkTarget{Kind: ResolverKindNode, Text: true}, "alice.eth", testChatKey)
	require.NoError(t, err)
	require.Equal(t, nodeResolverMethods.Methods["setText"].ID, data[:4])
}

func TestLinkCalldataForUnsupportedResolverFails(t *testing.T) {
	_, err := LinkCalldata(&LinkTarget{}, "alice.eth", testChatKey)
	require.ErrorIs(t, err, ErrUnsupportedResolver)
}

func TestCanWrite(t *testing.T) {
	writer := common.HexToAddress("0x3333333333333333333333333333333333333333")
	chain := &fakeChain{resolvers: map[common.Address]*fakeResolver{testResolver: {writers: map[common.Address]bool{writer: true}}}}
	resolver := newTestResolver(chain)
	ctx := context.Background()

	ok, err := resolver.CanWrite(ctx, testChainID, writer, testResolver, []byte{1, 2, 3, 4})
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = resolver.CanWrite(ctx, testChainID, testAccount, testResolver, []byte{1, 2, 3, 4})
	require.NoError(t, err)
	require.False(t, ok)

	unreachable := common.HexToAddress("0x4444444444444444444444444444444444444444")
	_, err = resolver.CanWrite(ctx, testChainID, writer, unreachable, []byte{1, 2, 3, 4})
	require.Error(t, err)
	require.False(t, isRevert(err))
}
