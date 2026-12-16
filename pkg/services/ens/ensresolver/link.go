package ensresolver

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/status-im/status-go/internal/contracts/universalresolver"
	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/healthmanager/provider_errors"
	"github.com/status-im/status-go/pkg/multiformat"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
)

// AppStatusTextKey is the ENSIP-5 text record that links a name to a chat key.
const AppStatusTextKey = "app.status"

// ErrNoOwnResolver means the name has no resolver of its own, so it holds no records to write.
var ErrNoOwnResolver = errors.New("the name has no resolver of its own")

// ErrUnsupportedResolver means the name's resolver cannot hold a chat key record.
var ErrUnsupportedResolver = errors.New("the name's resolver cannot hold a chat key record")

var (
	pubkeyInterfaceID               = [4]byte{0xc8, 0x69, 0x02, 0x33}
	textInterfaceID                 = [4]byte{0x59, 0xd1, 0xd4, 0x3c}
	multicallInterfaceIDs           = [][4]byte{{0x4f, 0xbf, 0x04, 0x33}, {0xac, 0x96, 0x50, 0xd8}}
	permissionedResolverInterfaceID = [4]byte{0x8c, 0x24, 0x27, 0xcc}
)

// nodeResolverABI is the v1-style resolver interface, whose records are addressed by namehash.
const nodeResolverABI = `[` +
	`{"name":"supportsInterface","inputs":[{"type":"bytes4"}],"outputs":[{"type":"bool"}],"stateMutability":"view","type":"function"},` +
	`{"name":"setPubkey","inputs":[{"type":"bytes32"},{"type":"bytes32"},{"type":"bytes32"}],"outputs":[],"stateMutability":"nonpayable","type":"function"},` +
	`{"name":"setText","inputs":[{"type":"bytes32"},{"type":"string"},{"type":"string"}],"outputs":[],"stateMutability":"nonpayable","type":"function"},` +
	`{"name":"multicall","inputs":[{"type":"bytes[]"}],"outputs":[{"type":"bytes[]"}],"stateMutability":"nonpayable","type":"function"}` +
	`]`

// permissionedResolverABI is the ENSv2 PermissionedResolver interface, whose records are addressed by DNS-encoded name.
const permissionedResolverABI = `[` +
	`{"name":"setText","inputs":[{"type":"bytes"},{"type":"string"},{"type":"string"}],"outputs":[],"stateMutability":"nonpayable","type":"function"}` +
	`]`

const universalHelperABI = `[` +
	`{"name":"findExactOwner","inputs":[{"type":"bytes"}],"outputs":[{"type":"address"}],"stateMutability":"view","type":"function"}` +
	`]`

var (
	nodeResolverMethods         = mustParseABI(nodeResolverABI)
	permissionedResolverMethods = mustParseABI(permissionedResolverABI)
	universalHelperMethods      = mustParseABI(universalHelperABI)
)

// ResolverKind tells how a resolver's records are written.
type ResolverKind int

const (
	ResolverKindUnsupported ResolverKind = iota
	// ResolverKindNode takes records by namehash: ENS v1 resolvers and PublicResolverV2.
	ResolverKindNode
	// ResolverKindPermissioned takes records by DNS-encoded name: the ENSv2 PermissionedResolver.
	ResolverKindPermissioned
)

// LinkTarget is the resolver a chat key record of a name is written to.
type LinkTarget struct {
	Resolver  common.Address
	Kind      ResolverKind
	Pubkey    bool
	Text      bool
	Multicall bool
	// TextInUse is set when the `app.status` record holds a chat key, which reads prefer over pubkey.
	TextInUse bool
}

// revertCode is the JSON-RPC error code of a reverted eth_call.
const revertCode = 3

// isRevert reports an answer from the chain, as opposed to a failure to reach it.
func isRevert(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr rpc.Error
	if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == revertCode {
		return true
	}
	return provider_errors.IsVMError(err) || strings.Contains(err.Error(), undefinedOpcode)
}

// undefinedOpcode is how geth reports executing an opcode the chain doesn't define. Nodes
// on outdated fork rules answer the same, so it isn't shared with the wallet client.
const undefinedOpcode = "invalid opcode: opcode 0x"

// ownResolver returns the resolver set on the name itself.
func (e *EnsResolver) ownResolver(ctx context.Context, chainID uint64, username string) (common.Address, error) {
	universalResolver, err := e.contractMaker.NewUniversalResolver(chainID)
	if err != nil {
		return common.Address{}, err
	}

	callOpts := &bind.CallOpts{Context: ctx}
	resolverAddress, offset, err := universalResolver.FindResolver(callOpts, universalresolver.DNSEncode(username))
	if err != nil && !isRevert(err) {
		return common.Address{}, err
	}
	if err == nil && resolverAddress != (common.Address{}) && resolverAddress != ensV1ResolverByChainID[chainID] {
		if offset.Sign() != 0 {
			return common.Address{}, ErrNoOwnResolver
		}
		return resolverAddress, nil
	}
	if err == nil && resolverAddress == (common.Address{}) {
		owner, err := e.v2Owner(ctx, chainID, username)
		if err != nil {
			return common.Address{}, err
		}
		if owner != (common.Address{}) {
			return common.Address{}, ErrNoOwnResolver
		}
	}

	resolverAddress, err = e.registryResolver(ctx, chainID, walletCommon.NameHash(username))
	if errors.Is(err, errNoRegistryResolver) {
		return common.Address{}, ErrNoOwnResolver
	}
	return resolverAddress, err
}

// v2Owner returns the owner of an ENSv2 name, or the zero address for names ENSv2 does not own.
func (e *EnsResolver) v2Owner(ctx context.Context, chainID uint64, username string) (common.Address, error) {
	helper, ok := universalHelperByChainID[chainID]
	if !ok {
		return common.Address{}, nil
	}
	data, err := universalHelperMethods.Pack("findExactOwner", universalresolver.DNSEncode(username))
	if err != nil {
		return common.Address{}, err
	}
	output, err := e.call(ctx, chainID, ethereum.CallMsg{To: &helper, Data: data})
	if isRevert(err) {
		return common.Address{}, nil
	}
	if err != nil {
		return common.Address{}, err
	}
	values, err := universalHelperMethods.Unpack("findExactOwner", output)
	if err != nil {
		return common.Address{}, err
	}
	return *abi.ConvertType(values[0], new(common.Address)).(*common.Address), nil
}

func (e *EnsResolver) call(ctx context.Context, chainID uint64, msg ethereum.CallMsg) ([]byte, error) {
	backend, err := e.ethClientGetter.EthClient(chainID)
	if err != nil {
		return nil, err
	}
	return backend.CallContract(ctx, msg, nil)
}

// textChatKey returns the chat key held by the name's `app.status` text record, or "".
func (e *EnsResolver) textChatKey(ctx context.Context, chainID uint64, username string) (string, error) {
	output, _, err := e.resolve(ctx, chainID, username, "text", AppStatusTextKey)
	if isRevert(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	values, err := ensRecordMethods.Unpack("text", output)
	if err != nil {
		return "", nil
	}
	return ParseChatKey(*abi.ConvertType(values[0], new(string)).(*string)), nil
}

// ParseChatKey reads a chat key written as a compressed key (zQ3…), an uncompressed
// hex key (0x04…) or a status.app profile link, and returns it as uncompressed hex.
// Anything else answers "".
func ParseChatKey(value string) string {
	value = strings.TrimSpace(value)
	if i := strings.LastIndex(value, "#"); i >= 0 {
		value = value[i+1:]
	}
	if strings.HasPrefix(value, "z") {
		key, err := multiformat.DeserializeCompressedKey(value)
		if err != nil {
			return ""
		}
		value = key
	}
	value = strings.ToLower(value)
	if !strings.HasPrefix(value, "0x04") {
		return ""
	}
	raw, err := hexutil.Decode(value)
	if err != nil {
		return ""
	}
	if _, err := crypto.UnmarshalPubkey(raw); err != nil {
		return ""
	}
	return hexutil.Encode(raw)
}

// LinkTarget returns the resolver the name's chat key record is written to, and how.
func (e *EnsResolver) LinkTarget(ctx context.Context, chainID uint64, username string) (*LinkTarget, error) {
	if err := walletCommon.ValidateENSUsername(username); err != nil {
		return nil, err
	}

	resolverAddress, err := e.ownResolver(ctx, chainID, username)
	if err != nil {
		return nil, err
	}

	target := &LinkTarget{Resolver: resolverAddress}
	permissioned, err := e.supportsInterface(ctx, chainID, resolverAddress, permissionedResolverInterfaceID)
	if err != nil {
		return nil, err
	}
	if permissioned {
		target.Kind = ResolverKindPermissioned
		return target, nil
	}

	for _, profile := range []struct {
		id        [4]byte
		supported *bool
	}{
		{pubkeyInterfaceID, &target.Pubkey},
		{textInterfaceID, &target.Text},
	} {
		if *profile.supported, err = e.supportsInterface(ctx, chainID, resolverAddress, profile.id); err != nil {
			return nil, err
		}
	}
	for _, id := range multicallInterfaceIDs {
		if target.Multicall {
			break
		}
		if target.Multicall, err = e.supportsInterface(ctx, chainID, resolverAddress, id); err != nil {
			return nil, err
		}
	}
	if target.Pubkey || target.Text {
		target.Kind = ResolverKindNode
	}
	if target.Pubkey && target.Text && !target.Multicall {
		textKey, err := e.textChatKey(ctx, chainID, username)
		if err != nil {
			return nil, err
		}
		target.TextInUse = textKey != ""
	}
	return target, nil
}

func (e *EnsResolver) supportsInterface(ctx context.Context, chainID uint64, resolverAddress common.Address, id [4]byte) (bool, error) {
	data, err := nodeResolverMethods.Pack("supportsInterface", id)
	if err != nil {
		return false, err
	}
	output, err := e.call(ctx, chainID, ethereum.CallMsg{To: &resolverAddress, Data: data})
	if isRevert(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	values, err := nodeResolverMethods.Unpack("supportsInterface", output)
	if err != nil {
		return false, nil
	}
	return *abi.ConvertType(values[0], new(bool)).(*bool), nil
}

// LinkCalldata encodes the transaction that writes chatKey (uncompressed hex) to
// the name's chat key records on target.
func LinkCalldata(target *LinkTarget, username, chatKey string) ([]byte, error) {
	if target.Kind == ResolverKindUnsupported {
		return nil, ErrUnsupportedResolver
	}
	compressedKey, err := multiformat.SerializeLegacyKey(chatKey)
	if err != nil {
		return nil, err
	}
	if target.Kind == ResolverKindPermissioned {
		return permissionedResolverMethods.Pack("setText", universalresolver.DNSEncode(username), AppStatusTextKey, compressedKey)
	}

	writeText := target.Text && (target.Multicall || !target.Pubkey || target.TextInUse)
	writePubkey := target.Pubkey && (target.Multicall || !writeText)

	node := [32]byte(walletCommon.NameHash(username))
	var calls [][]byte
	if writePubkey {
		x, y := walletCommon.ExtractCoordinates(chatKey)
		setPubkey, err := nodeResolverMethods.Pack("setPubkey", node, x, y)
		if err != nil {
			return nil, err
		}
		calls = append(calls, setPubkey)
	}
	if writeText {
		setText, err := nodeResolverMethods.Pack("setText", node, AppStatusTextKey, compressedKey)
		if err != nil {
			return nil, err
		}
		calls = append(calls, setText)
	}

	switch len(calls) {
	case 0:
		return nil, ErrUnsupportedResolver
	case 1:
		return calls[0], nil
	}
	return nodeResolverMethods.Pack("multicall", calls)
}

// CanWrite reports whether the transaction would succeed when sent from `from`.
func (e *EnsResolver) CanWrite(ctx context.Context, chainID uint64, from, to common.Address, data []byte) (bool, error) {
	_, err := e.call(ctx, chainID, ethereum.CallMsg{From: from, To: &to, Data: data})
	if isRevert(err) {
		return false, nil
	}
	return err == nil, err
}
