package communitytokens

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/pubsub"
	"github.com/status-im/status-go/pkg/security"
	"github.com/status-im/status-go/pkg/services/networks"
)

type contractTestNetworks struct {
	networks.ManagerInterface
	network *params.Network
}

func (n contractTestNetworks) Find(uint64) *params.Network   { return n.network }
func (contractTestNetworks) GetPublisher() *pubsub.Publisher { return pubsub.NewPublisher() }

func TestContractMetadataCancelsInFlightRPC(t *testing.T) {
	for _, kind := range []string{"ERC20", "ERC721"} {
		t.Run(kind, func(t *testing.T) {
			started := make(chan string, 1)
			cancelled := make(chan struct{}, 1)
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var call struct {
					Method string
				}
				if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				// Read the request to EOF so the server observes a disconnected client.
				_, _ = io.Copy(io.Discard, req.Body)
				started <- call.Method
				select {
				case <-req.Context().Done():
					cancelled <- struct{}{}
				case <-release:
				}
			}))
			t.Cleanup(server.Close)
			defer close(release)

			const chainID = 1
			const address = "0x0000000000000000000000000000000000000001"
			rpcClient, err := rpc.NewClient(rpc.ClientConfig{NetworkManager: contractTestNetworks{network: &params.Network{
				ChainID: chainID, RpcProviders: []params.RpcProvider{*params.NewUserProvider(chainID, "local", security.NewSensitiveString(server.URL), false)},
			}}})
			require.NoError(t, err)
			t.Cleanup(rpcClient.Stop)
			service := &Service{manager: NewManager(rpcClient, nil)}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				if kind == "ERC20" {
					_, err := service.GetAssetContractData(ctx, chainID, address)
					done <- err
				} else {
					_, err := service.GetCollectibleContractData(ctx, chainID, address)
					done <- err
				}
			}()

			select {
			case method := <-started:
				require.Equal(t, "eth_call", method)
			case err := <-done:
				t.Fatalf("contract lookup returned before the RPC started: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("contract RPC did not start")
			}
			cancel()
			select {
			case err := <-done:
				require.Error(t, err)
				if !errors.Is(err, context.Canceled) {
					require.ErrorContains(t, err, context.Canceled.Error())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("contract lookup did not return on cancellation")
			}
			select {
			case <-cancelled:
			case <-time.After(2 * time.Second):
				t.Fatal("server did not observe RPC cancellation")
			}
		})
	}
}
