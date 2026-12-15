package ens

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	goens "github.com/wealdtech/go-ens/v3"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/testutils"
)

type fixedTime struct{ now time.Time }

func (f fixedTime) Now() time.Time { return f.now }

// stallingENSNode serves an ENS registry and resolver that answer every name
// with its pubkey, except the stalled names, whose calls hang until release.
type stallingENSNode struct {
	server      *httptest.Server
	release     chan struct{}
	releaseOnce sync.Once
	stalledCall chan struct{}
	calls       atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func newStallingENSNode(t *testing.T, pubkeys map[string]string, stalled []string) *stallingENSNode {
	node := &stallingENSNode{release: make(chan struct{}), stalledCall: make(chan struct{}, 64)}
	nodeHex := func(name string) string {
		hash, err := goens.NameHash(name)
		require.NoError(t, err)
		return hex.EncodeToString(hash[:])
	}
	pubkeyByNode := map[string]string{}
	for name, pubkey := range pubkeys {
		pubkeyByNode[nodeHex(name)] = pubkey
	}
	stalledNodes := map[string]bool{}
	for _, name := range stalled {
		stalledNodes[nodeHex(name)] = true
	}
	word := func(hexValue string) string { return strings.Repeat("0", 64-len(hexValue)) + hexValue }

	node.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		node.calls.Add(1)
		current := node.inFlight.Add(1)
		defer node.inFlight.Add(-1)
		for {
			max := node.maxInFlight.Load()
			if current <= max || node.maxInFlight.CompareAndSwap(max, current) {
				break
			}
		}

		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return
		}
		result := "0x"
		if req.Method == "eth_call" {
			var call struct {
				Input string `json:"input"`
				Data  string `json:"data"`
			}
			_ = json.Unmarshal(req.Params[0], &call)
			input := strings.TrimPrefix(call.Input+call.Data, "0x")
			callNode := ""
			if len(input) >= 72 {
				callNode = input[8:72]
			}
			if stalledNodes[callNode] {
				node.stalledCall <- struct{}{}
				select {
				case <-node.release:
				case <-r.Context().Done():
					return
				}
			}
			switch {
			case strings.HasPrefix(input, "02571be3"): // registry owner
				result = "0x" + word("2222222222222222222222222222222222222222")
			case strings.HasPrefix(input, "0178b8bf"): // registry resolver
				result = "0x" + word("1111111111111111111111111111111111111111")
			case strings.HasPrefix(input, "3b3b57de"): // resolver addr
				result = "0x" + word("")
			case strings.HasPrefix(input, "c8690233"): // resolver pubkey
				result = "0x" + pubkeyByNode[callNode]
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%q}`, req.ID, result)
	}))
	return node
}

// Release lets the stalled calls answer.
func (n *stallingENSNode) Release() {
	n.releaseOnce.Do(func() { close(n.release) })
}

func (n *stallingENSNode) Close() {
	n.Release()
	n.server.Close()
}

func TestVerifyRoundBoundsStalledLookups(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	require.NoError(t, sqlite.Migrate(db))
	defer db.Close()

	pubkeys := map[string]string{}
	keyOf := map[string]string{}
	names := []string{"a.eth", "b.eth", "c.eth", "d.eth", "e.eth", "stall1.eth", "stall2.eth"}
	for _, name := range names {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		raw := crypto.FromECDSAPub(&key.PublicKey)
		pubkeys[name] = hex.EncodeToString(raw[1:])
		keyOf[name] = "0x" + hex.EncodeToString(raw)
	}
	node := newStallingENSNode(t, pubkeys, []string{"stall1.eth", "stall2.eth"})
	defer node.Close()

	v := New(zap.NewNop(), fixedTime{time.Unix(1000, 0)}, db, node.server.URL, "")
	v.batchTimeout = time.Second
	for _, name := range names {
		_, err := v.Add(keyOf[name], name, 1)
		require.NoError(t, err)
	}

	started := time.Now()
	require.NoError(t, v.verify(t.Context(), node.server.URL, ""))
	require.Less(t, time.Since(started), 3*time.Second)
	require.LessOrEqual(t, node.maxInFlight.Load(), int32(maxConcurrentLookups))

	stopped := make(chan struct{})
	var once sync.Once
	go func() {
		_ = v.Stop()
		once.Do(func() { close(stopped) })
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop blocked on stalled lookups")
	}

	for _, name := range names {
		record, err := v.persistence.GetVerifiedRecord(keyOf[name])
		require.NoError(t, err)
		if strings.HasPrefix(name, "stall") {
			require.Nil(t, record, name)
			continue
		}
		require.NotNil(t, record, name)
	}
	var retries uint64
	require.NoError(t, db.QueryRow(`SELECT verification_retries FROM ens_verification_records WHERE public_key = ?`, keyOf["stall1.eth"]).Scan(&retries))
	require.Equal(t, uint64(1), retries)
}

func newRecheckPersistence(t *testing.T) *Persistence {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	require.NoError(t, sqlite.Migrate(db))
	t.Cleanup(func() { _ = db.Close() })
	return NewPersistence(db)
}

func failForGood(t *testing.T, persistence *Persistence, failedAt time.Time) {
	_, err := persistence.AddRecord(VerificationRecord{PublicKey: "0x01", Name: "alice.eth", Clock: 1}, uint64(failedAt.Unix()))
	require.NoError(t, err)
	at := uint64(failedAt.Unix())
	require.NoError(t, updateRecords(persistence, []*VerificationRecord{{
		PublicKey: "0x01", Name: "alice.eth", VerifiedAt: at, VerificationRetries: maxRetries, NextRetry: at,
	}}))
}

func dueKeys(t *testing.T, persistence *Persistence, now time.Time) []string {
	due, err := persistence.GetENSToBeVerified(uint64(now.Unix()))
	require.NoError(t, err)
	keys := []string{}
	for _, r := range due {
		keys = append(keys, r.PublicKey)
	}
	return keys
}

func TestFinalFailureWithoutReclaimIsNotRechecked(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	require.NoError(t, sqlite.Migrate(db))
	defer db.Close()
	failedAt := time.Unix(200000, 0)
	failForGood(t, NewPersistence(db), failedAt)
	node := newStallingENSNode(t, map[string]string{}, nil)
	defer node.Close()

	v := New(zap.NewNop(), fixedTime{failedAt.Add(48 * time.Hour)}, db, node.server.URL, "")
	require.NoError(t, v.verify(t.Context(), node.server.URL, ""))
	require.NoError(t, v.Stop())

	var retries, nextRetry uint64
	require.NoError(t, db.QueryRow(`SELECT verification_retries, next_retry FROM ens_verification_records WHERE public_key = ?`, "0x01").Scan(&retries, &nextRetry))
	require.Equal(t, maxRetries, retries)
	require.Equal(t, uint64(failedAt.Unix()), nextRetry)
	require.Zero(t, node.calls.Load())
}

func TestReclaimADayAfterFinalFailureIsRechecked(t *testing.T) {
	persistence := newRecheckPersistence(t)
	failedAt := time.Unix(200000, 0)
	failForGood(t, persistence, failedAt)
	now := failedAt.Add(recheckFinalAfter)

	_, err := persistence.AddRecord(VerificationRecord{PublicKey: "0x01", Name: "alice.eth", Clock: 2}, uint64(now.Unix()))
	require.NoError(t, err)

	require.Equal(t, []string{"0x01"}, dueKeys(t, persistence, now))
}

func TestReclaimWithinADayOfFinalFailureIsNotRechecked(t *testing.T) {
	persistence := newRecheckPersistence(t)
	failedAt := time.Unix(200000, 0)
	failForGood(t, persistence, failedAt)
	now := failedAt.Add(recheckFinalAfter - time.Hour)

	_, err := persistence.AddRecord(VerificationRecord{PublicKey: "0x01", Name: "alice.eth", Clock: 2}, uint64(now.Unix()))
	require.NoError(t, err)

	require.Empty(t, dueKeys(t, persistence, now))
}

func TestVerifyRoundLeavesLookupsThatNeverStartedUntouched(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	require.NoError(t, sqlite.Migrate(db))
	defer db.Close()

	var names, keys []string
	pubkeys := map[string]string{}
	for i := 0; i < 7; i++ {
		name := fmt.Sprintf("stall%d.eth", i)
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		raw := crypto.FromECDSAPub(&key.PublicKey)
		names = append(names, name)
		keys = append(keys, "0x"+hex.EncodeToString(raw))
		pubkeys[name] = hex.EncodeToString(raw[1:])
	}
	node := newStallingENSNode(t, pubkeys, names)
	defer node.Close()

	v := New(zap.NewNop(), fixedTime{time.Unix(1000, 0)}, db, node.server.URL, "")
	v.batchTimeout = 200 * time.Millisecond
	for i, name := range names {
		_, err := v.Add(keys[i], name, 1)
		require.NoError(t, err)
	}

	require.NoError(t, v.verify(t.Context(), node.server.URL, ""))
	require.NoError(t, v.Stop())

	retried, untouched := 0, 0
	for _, key := range keys {
		var retries, nextRetry uint64
		require.NoError(t, db.QueryRow(`SELECT verification_retries, next_retry FROM ens_verification_records WHERE public_key = ?`, key).Scan(&retries, &nextRetry))
		switch retries {
		case 1:
			retried++
		case 0:
			require.Zero(t, nextRetry)
			untouched++
		}
	}
	require.Equal(t, maxConcurrentLookups, retried)
	require.Equal(t, len(keys)-maxConcurrentLookups, untouched)
}

func TestVerdictForAReplacedNameIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name         string
		answerOwnKey bool
	}{{"verified", true}, {"mismatch", false}} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
			require.NoError(t, err)
			require.NoError(t, sqlite.Migrate(db))
			defer db.Close()

			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			raw := crypto.FromECDSAPub(&key.PublicKey)
			pk := "0x" + hex.EncodeToString(raw)
			answer := hex.EncodeToString(raw[1:])
			if !tc.answerOwnKey {
				other, err := crypto.GenerateKey()
				require.NoError(t, err)
				answer = hex.EncodeToString(crypto.FromECDSAPub(&other.PublicKey)[1:])
			}
			node := newStallingENSNode(t, map[string]string{"a.eth": answer}, []string{"a.eth"})
			defer node.Close()

			v := New(zap.NewNop(), fixedTime{time.Unix(1000, 0)}, db, node.server.URL, "")
			published := make(chan []*VerificationRecord, 1)
			v.subscriptions = append(v.subscriptions, published)
			_, err = v.Add(pk, "a.eth", 1)
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() { done <- v.verify(t.Context(), node.server.URL, "") }()
			<-node.stalledCall
			_, err = v.Add(pk, "b.eth", 2)
			require.NoError(t, err)
			node.Release()
			require.NoError(t, <-done)
			require.NoError(t, v.Stop())

			var name string
			var verified bool
			var retries uint64
			require.NoError(t, db.QueryRow(`SELECT name, verified, verification_retries FROM ens_verification_records WHERE public_key = ?`, pk).Scan(&name, &verified, &retries))
			require.Equal(t, "b.eth", name)
			require.False(t, verified)
			require.Zero(t, retries)
			select {
			case records := <-published:
				require.Empty(t, records)
			default:
			}
		})
	}
}

func updateRecords(p *Persistence, records []*VerificationRecord) error {
	updated, err := p.UpdateRecords(records)
	if err == nil && len(updated) != len(records) {
		err = fmt.Errorf("updated %d of %d records", len(updated), len(records))
	}
	return err
}

func TestVerifyRoundStartsContactsLookupsFirst(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	require.NoError(t, sqlite.Migrate(db))
	defer db.Close()

	var names, keys []string
	pubkeys := map[string]string{}
	for i := 0; i < 7; i++ {
		name := fmt.Sprintf("stall%d.eth", i)
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		raw := crypto.FromECDSAPub(&key.PublicKey)
		names = append(names, name)
		keys = append(keys, "0x"+hex.EncodeToString(raw))
		pubkeys[name] = hex.EncodeToString(raw[1:])
	}
	contacts := map[string]bool{keys[4]: true, keys[5]: true, keys[6]: true}
	node := newStallingENSNode(t, pubkeys, names)
	defer node.Close()

	v := New(zap.NewNop(), fixedTime{time.Unix(1000, 0)}, db, node.server.URL, "")
	v.batchTimeout = 200 * time.Millisecond
	v.SetPriority(func(publicKey string) bool { return contacts[publicKey] })
	for i, name := range names {
		_, err := v.Add(keys[i], name, 1)
		require.NoError(t, err)
	}

	require.NoError(t, v.verify(t.Context(), node.server.URL, ""))
	require.NoError(t, v.Stop())

	started := map[string]bool{}
	for _, key := range keys {
		var retries uint64
		require.NoError(t, db.QueryRow(`SELECT verification_retries FROM ens_verification_records WHERE public_key = ?`, key).Scan(&retries))
		if retries > 0 {
			started[key] = true
		}
	}
	require.Equal(t, contacts, started, "the lookup slots go to contacts first")
}
