package ens

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/status-im/go-wallet-sdk/pkg/ethclient"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
)

func TestNextBatchPutsPriorityKeysFirstAndCaps(t *testing.T) {
	var due []*VerificationRecord
	for i := 0; i < maxNamesPerBatch+5; i++ {
		due = append(due, &VerificationRecord{PublicKey: fmt.Sprintf("stranger-%d", i), NextRetry: uint64(i)})
	}
	due = append(due, &VerificationRecord{PublicKey: "contact", NextRetry: 1000})

	v := &Verifier{}
	v.SetPriority(func(publicKey string) bool { return publicKey == "contact" })
	batch := v.nextBatch(due)

	require.Len(t, batch, maxNamesPerBatch)
	require.Equal(t, "contact", batch[0].PublicKey)
	require.Equal(t, "stranger-0", batch[1].PublicKey)
}

func TestApplyResponses(t *testing.T) {
	verified := &VerificationRecord{PublicKey: "0xa", Name: "a.eth"}
	mismatch := &VerificationRecord{PublicKey: "0xb", Name: "b.eth"}
	failed := &VerificationRecord{PublicKey: "0xc", Name: "c.eth"}
	unanswered := &VerificationRecord{PublicKey: "0xd", Name: "d.eth"}

	v := &Verifier{logger: zap.NewNop()}
	started := map[string]bool{"0xa": true, "0xb": true, "0xc": true, "0xd": true}
	v.applyResponses([]*VerificationRecord{verified, mismatch, failed, unanswered}, started, map[string]Response{
		"0xa": {PublicKeyString: "a", Verified: true},
		"0xb": {PublicKeyString: "b", Verified: false},
		"0xc": {PublicKeyString: "c", Error: fmt.Errorf("rpc unavailable")},
	}, 100)

	require.True(t, verified.Verified)
	require.Zero(t, verified.VerificationRetries)

	require.False(t, mismatch.Verified)
	require.Equal(t, maxRetries-negativeAnswerRetries, mismatch.VerificationRetries, "a negative chain answer is retried a couple of times")

	require.Equal(t, uint64(1), failed.VerificationRetries)
	require.Equal(t, uint64(1), unanswered.VerificationRetries)
	require.Equal(t, uint64(100), unanswered.VerifiedAt)
}

func TestRecordValidity(t *testing.T) {
	require.True(t, (&VerificationRecord{Name: "alice.eth", Clock: 1}).Valid())
	require.False(t, (&VerificationRecord{Name: "alice.com", Clock: 1}).Valid())
	require.False(t, (&VerificationRecord{Name: strings.Repeat("a", maxNameLength) + ".eth", Clock: 1}).Valid())
}

// resolverReturningNothing serves an ENS registry that knows the name and a
// resolver that answers every pubkey call with empty data.
func resolverReturningNothing(t *testing.T) *httptest.Server {
	return ensNodeWithOwner(t, "2222222222222222222222222222222222222222")
}

func ensNodeWithOwner(t *testing.T, owner string) *httptest.Server {
	return ensNode(t, owner, "0x1111111111111111111111111111111111111111")
}

// ensNode serves an ENS registry answering every name with owner and resolver.
// A zero resolver has no code.
func ensNode(t *testing.T, owner, resolver string) *httptest.Server {
	const zeroAddress = "0x0000000000000000000000000000000000000000"
	word := func(hexValue string) string {
		return "0x" + strings.Repeat("0", 64-len(hexValue)) + hexValue
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))

		result := "0x"
		switch req.Method {
		case "eth_getCode":
			var address string
			require.NoError(t, json.Unmarshal(req.Params[0], &address))
			if address != zeroAddress {
				result = "0x60"
			}
		case "eth_call":
			var call struct {
				To    string `json:"to"`
				Input string `json:"input"`
				Data  string `json:"data"`
			}
			require.NoError(t, json.Unmarshal(req.Params[0], &call))
			input := call.Input + call.Data
			switch {
			case strings.EqualFold(call.To, zeroAddress):
			case strings.HasPrefix(input, "0x02571be3"): // registry owner
				result = word(owner)
			case strings.HasPrefix(input, "0x0178b8bf"): // registry resolver
				result = word(resolver[2:])
			case strings.HasPrefix(input, "0x3b3b57de"): // resolver addr
				result = word("")
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%q}`, req.ID, result)
	}))
}

func TestVerifyENSNameSurvivesResolverWithoutPubkeyData(t *testing.T) {
	server := resolverReturningNothing(t)
	defer server.Close()

	rpcClient, err := rpc.Dial(server.URL)
	require.NoError(t, err)
	defer rpcClient.Close()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&key.PublicKey))

	v := &Verifier{logger: zap.NewNop()}
	response := v.verifyENSName(t.Context(), Details{Name: "alice.eth", PublicKeyString: publicKey}, ethclient.NewClient(rpcClient))

	require.False(t, response.Verified)
	require.Error(t, response.Error)
}

func TestVerifyENSNameWithoutResolverIsFinal(t *testing.T) {
	server := ensNode(t, "2222222222222222222222222222222222222222", "0x0000000000000000000000000000000000000000")
	defer server.Close()

	rpcClient, err := rpc.Dial(server.URL)
	require.NoError(t, err)
	defer rpcClient.Close()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&key.PublicKey))

	v := &Verifier{logger: zap.NewNop()}
	response := v.verifyENSName(t.Context(), Details{Name: "alice.eth", PublicKeyString: publicKey}, ethclient.NewClient(rpcClient))

	require.False(t, response.Verified)
	require.NoError(t, response.Error)
}

func TestVerifyENSNameOfUnregisteredNameIsFinal(t *testing.T) {
	server := ensNodeWithOwner(t, "")
	defer server.Close()

	rpcClient, err := rpc.Dial(server.URL)
	require.NoError(t, err)
	defer rpcClient.Close()

	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&key.PublicKey))

	v := &Verifier{logger: zap.NewNop()}
	response := v.verifyENSName(t.Context(), Details{Name: "alice.eth", PublicKeyString: publicKey}, ethclient.NewClient(rpcClient))

	require.False(t, response.Verified)
	require.NoError(t, response.Error)
}

func negativeAnswer(v *Verifier, record *VerificationRecord, now uint64) {
	v.applyResponses([]*VerificationRecord{record}, map[string]bool{record.PublicKey: true},
		map[string]Response{record.PublicKey: {Name: record.Name, PublicKeyString: record.PublicKey}}, now)
}

func TestNegativeChainAnswerIsRetriedSoonBeforeItIsFinal(t *testing.T) {
	v := &Verifier{logger: zap.NewNop()}
	record := &VerificationRecord{PublicKey: "0x01", Name: "alice.eth", Clock: 1}

	for i, now := range []uint64{1000, 1600} {
		negativeAnswer(v, record, now)
		require.False(t, record.failedForGood(), "answer %d may race a registration still being mined", i+1)
		require.Equal(t, now+uint64((10*time.Minute).Seconds()), record.NextRetry)
	}

	negativeAnswer(v, record, 2200)
	require.True(t, record.failedForGood())
}

func verifyWithChatKeyResolver(t *testing.T, resolve ChatKeyResolver) Response {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&key.PublicKey))

	v := &Verifier{logger: zap.NewNop()}
	v.SetChatKeyResolver(resolve)
	return v.verifyENSName(t.Context(), Details{Name: "alice.eth", PublicKeyString: publicKey}, nil)
}

func TestVerifyENSNameThroughChatKeyResolverWithoutLinkIsFinal(t *testing.T) {
	response := verifyWithChatKeyResolver(t, func(_ context.Context, name string) (string, error) {
		require.Equal(t, "alice.eth", name)
		return "", nil
	})
	require.False(t, response.Verified)
	require.NoError(t, response.Error)
}

func TestVerifyENSNameThroughChatKeyResolverMatchesKey(t *testing.T) {
	var key string
	v := &Verifier{logger: zap.NewNop()}
	v.SetChatKeyResolver(func(context.Context, string) (string, error) { return key, nil })

	generated, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&generated.PublicKey))
	key = "0x" + strings.ToUpper(publicKey)

	response := v.verifyENSName(t.Context(), Details{Name: "alice.eth", PublicKeyString: publicKey}, nil)
	require.True(t, response.Verified)
	require.NoError(t, response.Error)
}

func TestVerifyENSNameThroughChatKeyResolverRetriesWhenChainIsUnreachable(t *testing.T) {
	response := verifyWithChatKeyResolver(t, func(context.Context, string) (string, error) {
		return "", errors.New("connection refused")
	})
	require.False(t, response.Verified)
	require.Error(t, response.Error)
}

func TestVerifyENSNameThroughChatKeyResolverNormalizesClaimedName(t *testing.T) {
	generated, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&generated.PublicKey))

	v := &Verifier{logger: zap.NewNop()}
	v.SetChatKeyResolver(func(_ context.Context, name string) (string, error) {
		require.Equal(t, "alice.eth", name)
		return "0x" + publicKey, nil
	})
	response := v.verifyENSName(t.Context(), Details{Name: "Alice.eth", PublicKeyString: publicKey}, nil)
	require.True(t, response.Verified)
	require.NoError(t, response.Error)
}

func TestVerifyENSNameThroughChatKeyResolverOfNonEthNameIsFinal(t *testing.T) {
	generated, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&generated.PublicKey))

	v := &Verifier{logger: zap.NewNop()}
	v.SetChatKeyResolver(func(context.Context, string) (string, error) {
		t.Fatal("resolver called for a non-.eth name")
		return "", nil
	})
	response := v.verifyENSName(t.Context(), Details{Name: "alice.xyz", PublicKeyString: publicKey}, nil)
	require.False(t, response.Verified)
	require.NoError(t, response.Error)
}

func TestVerifyENSNameThroughChatKeyResolverAcceptsEmojiName(t *testing.T) {
	generated, err := crypto.GenerateKey()
	require.NoError(t, err)
	publicKey := hex.EncodeToString(crypto.FromECDSAPub(&generated.PublicKey))

	v := &Verifier{logger: zap.NewNop()}
	v.SetChatKeyResolver(func(_ context.Context, name string) (string, error) {
		require.Equal(t, "💩.eth", name)
		return "0x" + publicKey, nil
	})
	response := v.verifyENSName(t.Context(), Details{Name: "💩.eth", PublicKeyString: publicKey}, nil)
	require.True(t, response.Verified)
	require.NoError(t, response.Error)
}
