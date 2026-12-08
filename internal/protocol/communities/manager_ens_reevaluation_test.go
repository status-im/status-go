package communities

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/protocol/ens"
	"github.com/status-im/status-go/internal/protocol/protobuf"
)

func TestENSReevaluationPreservesAccessOnLookupFailure(t *testing.T) {
	for _, outcome := range []struct {
		name       string
		resolution string
		outage     bool
	}{
		{name: "provider outage", outage: true},
		{name: "confirmed mismatch", resolution: "other.eth"},
		{name: "missing record"},
		{name: "confirmed match", resolution: "member.eth"},
	} {
		t.Run(outcome.name, func(t *testing.T) {
			verifier := newReevaluationENSVerifier(t, outcome.resolution, outcome.outage)
			for _, permission := range []protobuf.CommunityTokenPermission_Type{
				protobuf.CommunityTokenPermission_BECOME_MEMBER,
				protobuf.CommunityTokenPermission_CAN_VIEW_AND_POST_CHANNEL,
			} {
				t.Run(permission.String(), func(t *testing.T) {
					m, community := newShutdownTestManager(t, nil, verifier,
						WithCollectiblesManager(&testCollectiblesManager{}),
						WithTokenBalanceManager(&testTokenBalanceManager{}),
					)
					member, err := crypto.GenerateKey()
					require.NoError(t, err)
					_, err = community.AddMember(&member.PublicKey, nil, community.Clock())
					require.NoError(t, err)

					const channelID = "ens-channel"
					_, err = community.CreateChat(channelID, &protobuf.CommunityChat{
						Identity: &protobuf.ChatIdentity{DisplayName: "ENS"},
						Permissions: &protobuf.CommunityPermissions{
							Access: protobuf.CommunityPermissions_AUTO_ACCEPT,
						},
					})
					require.NoError(t, err)
					_, err = community.AddMemberToChat(channelID, &member.PublicKey, nil, protobuf.CommunityMember_CHANNEL_ROLE_POSTER)
					require.NoError(t, err)
					_, err = community.UpsertTokenPermission(&protobuf.CommunityTokenPermission{
						Id:      "ens-permission",
						Type:    permission,
						ChatIds: []string{community.ChatID(channelID)},
						TokenCriteria: []*protobuf.TokenCriteria{{
							Type:       protobuf.CommunityTokenType_ENS,
							EnsPattern: "member.eth",
						}},
					})
					require.NoError(t, err)
					require.NoError(t, m.SaveCommunity(community))

					request := &RequestToJoin{
						PublicKey:   crypto.PubkeyToHex(&member.PublicKey),
						Clock:       1,
						CommunityID: community.ID(),
						State:       RequestToJoinStateAccepted,
					}
					request.CalculateID()
					require.NoError(t, m.SaveRequestToJoin(request))
					require.NoError(t, m.SaveRequestToJoinRevealedAddresses(request.ID, []*protobuf.RevealedAccount{{
						Address: gethcommon.HexToAddress("0x1").Hex(), ChainIds: []uint64{1},
					}}))

					subscription := m.Subscribe()
					_, _, err = m.reevaluateMembers(community.ID())
					if outcome.outage {
						require.ErrorContains(t, err, "cannot evaluate ENS permission")
						require.Empty(t, subscription)
					} else {
						require.NoError(t, err)
					}

					saved, err := m.GetByID(community.ID())
					require.NoError(t, err)
					keepsAccess := outcome.outage || outcome.resolution == "member.eth"
					require.Equal(t, keepsAccess || permission == protobuf.CommunityTokenPermission_CAN_VIEW_AND_POST_CHANNEL,
						saved.HasMember(&member.PublicKey))
					require.Equal(t, keepsAccess, saved.IsMemberInChat(&member.PublicKey, channelID))
					if outcome.outage {
						require.Equal(t, community.Clock(), saved.Clock())
					}
				})
			}
		})
	}
}

func newReevaluationENSVerifier(t *testing.T, name string, outage bool) *ens.Verifier {
	t.Helper()
	addressType, err := abi.NewType("address", "", nil)
	require.NoError(t, err)
	stringType, err := abi.NewType("string", "", nil)
	require.NoError(t, err)
	resolver := gethcommon.HexToAddress("0x2")
	resolverResult, err := (abi.Arguments{{Type: addressType}}).Pack(resolver)
	require.NoError(t, err)
	nameResult, err := (abi.Arguments{{Type: stringType}}).Pack(name)
	require.NoError(t, err)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if outage {
			http.Error(w, "provider unavailable", http.StatusServiceUnavailable)
			return
		}

		var call struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		var args struct{ To gethcommon.Address }
		if json.NewDecoder(req.Body).Decode(&call) != nil ||
			call.Method != "eth_call" || len(call.Params) == 0 || json.Unmarshal(call.Params[0], &args) != nil {
			http.Error(w, "expected an ENS contract call", http.StatusBadRequest)
			return
		}

		result := resolverResult
		if args.To == resolver {
			result = nameResult
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": call.ID, "result": hexutil.Encode(result),
		})
	}))
	t.Cleanup(server.Close)
	return ens.New(zap.NewNop(), nil, nil, server.URL, "")
}
