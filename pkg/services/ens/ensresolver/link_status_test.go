package ensresolver

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/contracts/universalresolver"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
)

var (
	ownerAccount    = common.HexToAddress("0x5555555555555555555555555555555555555555")
	delegateAccount = common.HexToAddress("0x6666666666666666666666666666666666666666")
	strangerAccount = common.HexToAddress("0x7777777777777777777777777777777777777777")
)

func v2NameChain(t *testing.T, text *string, writers ...common.Address) *fakeChain {
	canWrite := map[common.Address]bool{}
	for _, w := range writers {
		canWrite[w] = true
	}
	return &fakeChain{
		v2Owners:          map[string]common.Address{string(universalresolver.DNSEncode("alice.eth")): ownerAccount},
		universalResolver: records(t, text, nil),
		findResolver:      foundResolver(testResolver, 0),
		resolvers: map[common.Address]*fakeResolver{testResolver: {
			interfaces: map[[4]byte]bool{permissionedResolverInterfaceID: true},
			writers:    canWrite,
		}},
	}
}

func linkStatus(t *testing.T, chain *fakeChain, accounts ...common.Address) *LinkStatus {
	status, err := newTestResolver(chain).LinkStatus(context.Background(), testChainID, "alice.eth", testChatKey, accounts)
	require.NoError(t, err)
	return status
}

func v1NameChain(t *testing.T, text *string, pubkey *[2][32]byte, interfaces ...[4]byte) *fakeChain {
	supported := map[[4]byte]bool{}
	for _, id := range interfaces {
		supported[id] = true
	}
	node := walletCommon.NameHash("alice.eth")
	return &fakeChain{
		registryOwners:    map[common.Hash]common.Address{node: ownerAccount},
		registryResolvers: map[common.Hash]common.Address{node: testResolver},
		universalResolver: records(t, text, pubkey),
		resolvers: map[common.Address]*fakeResolver{testResolver: {
			interfaces: supported,
			writers:    map[common.Address]bool{ownerAccount: true},
		}},
	}
}

func TestLinkStatusLinkedNeedsNoOwnerNorWriteCheck(t *testing.T) {
	chain := v2NameChain(t, ptr(compressed(t, testChatKey)), ownerAccount)
	status := linkStatus(t, chain, ownerAccount)
	require.Equal(t, LinkStateLinked, status.State)
	require.Zero(t, chain.ownerCalls)
	require.Zero(t, chain.resolvers[testResolver].writes)
}

func TestLinkStatusLinkedThroughPubkeyRecord(t *testing.T) {
	chain := v1NameChain(t, nil, &[2][32]byte{testPubkeyX, testPubkeyY}, pubkeyInterfaceID)
	require.Equal(t, LinkStateLinked, linkStatus(t, chain, ownerAccount).State)
}

func TestLinkStatusOfV1NameWithMulticall(t *testing.T) {
	chain := v1NameChain(t, nil, nil, pubkeyInterfaceID, textInterfaceID, multicallInterfaceIDs[0])
	status := linkStatus(t, chain, ownerAccount)
	require.Equal(t, LinkStateLinkable, status.State)
	require.Equal(t, &ownerAccount, status.Writer)
	require.Equal(t, ownerAccount, status.Owner)
}

func TestLinkStatusOfV1NameWhoseTextRecordHoldsAnotherKey(t *testing.T) {
	chain := v1NameChain(t, ptr(compressed(t, otherChatKey)), &[2][32]byte{testPubkeyX, testPubkeyY}, pubkeyInterfaceID, textInterfaceID)
	resolver := newTestResolver(chain)
	status, err := resolver.LinkStatus(context.Background(), testChainID, "alice.eth", testChatKey, []common.Address{ownerAccount})
	require.NoError(t, err)
	require.Equal(t, LinkStateLinkedOtherKey, status.State)

	target, err := resolver.LinkTarget(context.Background(), testChainID, "alice.eth")
	require.NoError(t, err)
	data, err := LinkCalldata(target, "alice.eth", testChatKey)
	require.NoError(t, err)
	require.Equal(t, nodeResolverMethods.Methods["setText"].ID, data[:4])
}

func TestLinkStatusOfUnregisteredStatusUsernameIsAvailable(t *testing.T) {
	chain := &fakeChain{universalResolver: records(t, nil, nil)}
	status, err := newTestResolver(chain).LinkStatus(context.Background(), testChainID, "alice.stateofus.eth", testChatKey, []common.Address{ownerAccount})
	require.NoError(t, err)
	require.Equal(t, LinkStateAvailable, status.State)
}

func TestLinkStatusNormalizesTheName(t *testing.T) {
	chain := v2NameChain(t, nil, ownerAccount)
	status, err := newTestResolver(chain).LinkStatus(context.Background(), testChainID, "Alice.eth", testChatKey, []common.Address{ownerAccount})
	require.NoError(t, err)
	require.Equal(t, "alice.eth", status.Name)
	require.Equal(t, LinkStateLinkable, status.State)
	require.Equal(t, ownerAccount, status.Owner)
}

func TestLinkStatusOfInvalidNameNeedsNoLookup(t *testing.T) {
	for _, username := range []string{"a_b.eth", "a b.eth", "alice.com", "a..eth", "alice.stateofus.eth.stateofus.eth"} {
		status, err := newTestResolver(&fakeChain{}).LinkStatus(context.Background(), testChainID, username, testChatKey, nil)
		require.NoError(t, err, username)
		require.Equal(t, LinkStateInvalidName, status.State, username)
	}
}

func TestLinkStatusOfStatusUsernameTheRegistrarWouldSlash(t *testing.T) {
	for username, want := range map[string]NotRegistrableReason{
		"ab.stateofus.eth":             NotRegistrableTooShort,
		"a-bcd.stateofus.eth":          NotRegistrableInvalidCharacters,
		"ö.stateofus.eth":              NotRegistrableInvalidCharacters,
		"0xabcdef123456.stateofus.eth": NotRegistrableAddressLike,
	} {
		chain := &fakeChain{universalResolver: records(t, nil, nil), usernameMinLength: 3}
		status, err := newTestResolver(chain).LinkStatus(context.Background(), testChainID, username, testChatKey, []common.Address{ownerAccount})
		require.NoError(t, err, username)
		require.Equal(t, LinkStateNotRegistrable, status.State, username)
		require.Equal(t, want, status.Reason, username)
		if want == NotRegistrableTooShort {
			require.Equal(t, uint64(3), status.MinLength)
		}
	}
}

func TestLinkStatusOfStatusUsernameAtTheMinimumLengthIsAvailable(t *testing.T) {
	chain := &fakeChain{universalResolver: records(t, nil, nil), usernameMinLength: 3}
	status, err := newTestResolver(chain).LinkStatus(context.Background(), testChainID, "abc.stateofus.eth", testChatKey, []common.Address{ownerAccount})
	require.NoError(t, err)
	require.Equal(t, LinkStateAvailable, status.State)
	require.Empty(t, status.Reason)
}

func TestLinkStatusFailsWhenAnyLookupFails(t *testing.T) {
	chain := v2NameChain(t, nil, ownerAccount)
	chain.ownerErr = errNoResponse
	_, err := newTestResolver(chain).LinkStatus(context.Background(), testChainID, "alice.eth", testChatKey, []common.Address{ownerAccount})
	require.ErrorIs(t, err, errNoResponse)

	chain = v2NameChain(t, nil, ownerAccount)
	chain.resolvers = map[common.Address]*fakeResolver{}
	chain.findResolver = foundResolver(common.HexToAddress("0x4444444444444444444444444444444444444444"), 0)
	_, err = newTestResolver(chain).LinkStatus(context.Background(), testChainID, "alice.eth", testChatKey, []common.Address{ownerAccount})
	require.Error(t, err)
}

func TestLinkStatusLinkablePrefersOwner(t *testing.T) {
	status := linkStatus(t, v2NameChain(t, nil, ownerAccount, delegateAccount), delegateAccount, ownerAccount)
	require.Equal(t, LinkStateLinkable, status.State)
	require.Equal(t, &ownerAccount, status.Writer)
}

func TestLinkStatusLinkableByWriterWhoIsNotOwner(t *testing.T) {
	status := linkStatus(t, v2NameChain(t, nil, delegateAccount), strangerAccount, delegateAccount)
	require.Equal(t, LinkStateLinkable, status.State)
	require.Equal(t, &delegateAccount, status.Writer)
	require.Equal(t, ownerAccount, status.Owner)
}

func TestLinkStatusLinkedOtherKey(t *testing.T) {
	status := linkStatus(t, v2NameChain(t, ptr(compressed(t, otherChatKey)), ownerAccount), ownerAccount)
	require.Equal(t, LinkStateLinkedOtherKey, status.State)
}

func TestLinkStatusNotWritable(t *testing.T) {
	status := linkStatus(t, v2NameChain(t, nil, ownerAccount), strangerAccount)
	require.Equal(t, LinkStateNotWritable, status.State)
	require.Nil(t, status.Writer)
}

func TestLinkStatusUnsupportedResolver(t *testing.T) {
	chain := v2NameChain(t, nil, ownerAccount)
	chain.resolvers[testResolver].interfaces = nil
	require.Equal(t, LinkStateUnsupportedResolver, linkStatus(t, chain, ownerAccount).State)
}

func TestLinkStatusWithoutOwnResolver(t *testing.T) {
	chain := v2NameChain(t, nil, ownerAccount)
	chain.findResolver = foundResolver(testResolver, 6)
	require.Equal(t, LinkStateNoResolver, linkStatus(t, chain, ownerAccount).State)

	chain.v2Owners = nil
	require.Equal(t, LinkStateNotFound, linkStatus(t, chain, ownerAccount).State)
}

func TestLinkStatusChecksEachAccountOnce(t *testing.T) {
	chain := v2NameChain(t, nil)
	linkStatus(t, chain, strangerAccount, strangerAccount, delegateAccount, delegateAccount)
	require.Equal(t, 2, chain.resolvers[testResolver].writes)
}

func TestLinkStatusFailsWhenAWriteCheckFails(t *testing.T) {
	chain := v2NameChain(t, nil)
	chain.resolvers[testResolver].writeErr = errNoResponse
	_, err := newTestResolver(chain).LinkStatus(context.Background(), testChainID, "alice.eth", testChatKey, []common.Address{ownerAccount})
	require.ErrorIs(t, err, errNoResponse)
}
