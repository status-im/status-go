package ensresolver

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/contracts/universalresolver"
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

func TestLinkStatusLinked(t *testing.T) {
	status := linkStatus(t, v2NameChain(t, ptr(compressed(t, testChatKey)), ownerAccount), ownerAccount)
	require.Equal(t, LinkStateLinked, status.State)
	require.Equal(t, ownerAccount, status.Owner)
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
