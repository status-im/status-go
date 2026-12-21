package waku

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/stretchr/testify/require"
	"github.com/waku-org/go-waku/waku/v2/dnsdisc"

	"github.com/status-im/status-go/pkg/messaging/waku/osdns"
)

type recordingResolver struct {
	inner mapResolver

	mu      sync.Mutex
	lookups []string
}

func (r *recordingResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	r.mu.Lock()
	r.lookups = append(r.lookups, name)
	r.mu.Unlock()
	return r.inner.LookupTXT(ctx, name)
}

func (r *recordingResolver) lookupCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.lookups)
}

func newDNSDiscoveryTestNode(t *testing.T) *enode.Node {
	t.Helper()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	db, err := enode.OpenDB("")
	require.NoError(t, err)
	t.Cleanup(db.Close)

	local := enode.NewLocalNode(db, key)
	local.Set(enr.IPv4(net.IPv4(127, 0, 0, 1)))
	local.Set(enr.TCP(30303))
	local.Set(enr.UDP(30303))
	return local.Node()
}

func newDNSDiscoveryTestTree(t *testing.T, domain string) (*recordingResolver, string, *enode.Node) {
	t.Helper()

	node := newDNSDiscoveryTestNode(t)
	tree, url := makeTestTree(domain, []*enode.Node{node}, nil)
	return &recordingResolver{inner: mapResolver(tree.ToTXT(domain))}, url, node
}

func TestDNSDiscoveryOptionsUsesConfiguredResolver(t *testing.T) {
	resolver, url, node := newDNSDiscoveryTestTree(t, "configured-resolver.test")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	discovered, err := dnsdisc.RetrieveNodes(ctx, url, dnsDiscoveryOptions("", resolver)...)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	require.Equal(t, node.ID(), discovered[0].ENR.ID())
	require.NotZero(t, resolver.lookupCount(), "discovery must query the configured resolver")
}

func TestDNSDiscoveryOptionsUsesNameserverWhenNoResolver(t *testing.T) {
	resolver, url, node := newDNSDiscoveryTestTree(t, "nameserver.test")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	discovered, err := dnsdisc.RetrieveNodes(ctx, url, dnsDiscoveryOptions("", resolver)...)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	require.Equal(t, node.ID(), discovered[0].ENR.ID())

	nsCtx, nsCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer nsCancel()

	_, err = dnsdisc.RetrieveNodes(nsCtx, url, dnsDiscoveryOptions("127.0.0.1", nil)...)
	require.Error(t, err)
	require.Contains(t, err.Error(), "127.0.0.1:53", "nameserver discovery must dial the configured nameserver")
}

func TestDNSDiscoveryOptionsFallsBackToOSResolverWhenNameserverEmpty(t *testing.T) {
	resolver, url, node := newDNSDiscoveryTestTree(t, "os-fallback.test")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	discovered, err := dnsdisc.RetrieveNodes(ctx, url, dnsDiscoveryOptions("", resolver)...)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	require.Equal(t, node.ID(), discovered[0].ENR.ID())

	fallbackCtx, fallbackCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer fallbackCancel()

	_, err = dnsdisc.RetrieveNodes(fallbackCtx, url, dnsDiscoveryOptions("", nil)...)
	require.Error(t, err, "the OS/Go resolver must not see a tree that exists only in the configured resolver")
	require.NotContains(t, err.Error(), "127.0.0.1:53")
	if osdns.New() == nil {
		require.NotContains(t, err.Error(), "osdns:", "this platform uses Go's own resolver")
	}
}

func TestDNSDiscoveryOptionsKeepsNameserverAndResolverTogether(t *testing.T) {
	resolver, url, _ := newDNSDiscoveryTestTree(t, "nameserver-and-resolver.test")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := dnsdisc.RetrieveNodes(ctx, url, dnsDiscoveryOptions("1.1.1.1", resolver)...)
	require.ErrorIs(t, err, dnsdisc.ErrExclusiveOpts)
	require.Zero(t, resolver.lookupCount(), "exclusive nameserver and resolver options must fail before TXT lookups")
}
