package ens

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math/big"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/adraffy/go-ens-normalize/ensip15"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/pkg/errors"
	"github.com/status-im/go-wallet-sdk/pkg/ethclient"
	"github.com/wealdtech/go-ens/v3"
	"go.uber.org/zap"

	gethcommon "github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/pausable"
	"github.com/status-im/status-go/internal/timesource"
	"github.com/status-im/status-go/internal/traffic"
)

const contractQueryTimeout = 5000 * time.Millisecond

const ensVerifyInterval = 30 * time.Second

const verifyBatchTimeout = 15 * time.Second

// ChatKeyResolver returns the chat key linked to an ENS name as uncompressed hex,
// "" when it has none. It fails only when the chain could not be asked.
type ChatKeyResolver func(ctx context.Context, name string) (string, error)

type Verifier struct {
	chatKeyResolver ChatKeyResolver
	online          bool
	persistence     *Persistence
	logger          *zap.Logger
	timesource      timesource.Provider
	subscriptions   []chan []*VerificationRecord
	isPriority      func(publicKey string) bool
	rpcEndpoint     string
	contractAddress string
	quit            chan struct{}
	quitWg          sync.WaitGroup
	batchTimeout    time.Duration

	pause pausable.PauseBroadcaster
}

func New(logger *zap.Logger, timesource timesource.Provider, db *sql.DB, rpcEndpoint, contractAddress string) *Verifier {
	persistence := NewPersistence(db)
	return &Verifier{
		logger:          logger,
		persistence:     persistence,
		timesource:      timesource,
		rpcEndpoint:     rpcEndpoint,
		contractAddress: contractAddress,
		quit:            make(chan struct{}),
		batchTimeout:    verifyBatchTimeout,
	}
}

// SetChatKeyResolver makes the verifier read chat key records through r instead
// of its own RPC endpoint.
func (v *Verifier) SetChatKeyResolver(r ChatKeyResolver) {
	v.chatKeyResolver = r
}

func (v *Verifier) Start() error {
	v.quitWg.Add(1)
	go v.verifyLoop()
	return nil
}

func (v *Verifier) Stop() error {
	close(v.quit)
	v.quitWg.Wait()
	return nil
}

func (v *Verifier) GetVerifiedRecord(pk string) (*VerificationRecord, error) {
	return v.persistence.GetVerifiedRecord(pk)
}

func (v *Verifier) WithdrawClaim(pk string, clock uint64) error {
	return v.persistence.WithdrawClaim(pk, clock)
}

func (v *Verifier) Add(pk, ensName string, clock uint64) (*VerificationRecord, error) {
	record := VerificationRecord{PublicKey: pk, Name: ensName, Clock: clock}
	return v.persistence.AddRecord(record, uint64(v.timesource.Now().Unix()))
}

func (v *Verifier) SetOnline(online bool) {
	v.online = online
}

// SetPaused stops/resumes the periodic ENS verification ticker.
func (v *Verifier) SetPaused(paused bool) {
	if paused {
		v.pause.MarkPaused()
	} else {
		v.pause.MarkResumed()
	}
}

func (v *Verifier) verifyLoop() {
	defer panics.LogOnPanic()
	defer v.quitWg.Done()

	sub := v.pause.Subscribe()
	defer sub.Unsubscribe()
	pt := pausable.NewPausableTicker(pausable.PausableTickerConfig{
		Interval: ensVerifyInterval,
		OnTick: func() {
			if !v.online || (v.chatKeyResolver == nil && (v.rpcEndpoint == "" || v.contractAddress == "")) {
				return
			}
			if err := v.verify(context.Background(), v.rpcEndpoint, v.contractAddress); err != nil {
				v.logger.Error("verify loop failed", zap.Error(err))
			}
		},
	}, sub.C())
	pt.Run(v.quit)
}

func (v *Verifier) Subscribe() chan []*VerificationRecord {
	c := make(chan []*VerificationRecord)
	v.subscriptions = append(v.subscriptions, c)
	return c
}

// SetPriority sets which keys are verified first when more names are due than one
// round verifies, so names claimed by strangers cannot delay those of contacts.
func (v *Verifier) SetPriority(isPriority func(publicKey string) bool) {
	v.isPriority = isPriority
}

// nextBatch picks the names verified in this round: priority keys first, then the
// longest waiting.
func (v *Verifier) nextBatch(due []*VerificationRecord) []*VerificationRecord {
	priority := func(r *VerificationRecord) bool { return v.isPriority != nil && v.isPriority(r.PublicKey) }
	sort.SliceStable(due, func(i, j int) bool {
		if pi, pj := priority(due[i]), priority(due[j]); pi != pj {
			return pi
		}
		return due[i].NextRetry < due[j].NextRetry
	})
	if len(due) > maxNamesPerBatch {
		due = due[:maxNamesPerBatch]
	}
	return due
}

func (v *Verifier) publish(records []*VerificationRecord) {
	v.logger.Info("publishing records", zap.Any("records", records))
	// Publish on channels, drop if buffer is full
	for _, s := range v.subscriptions {
		select {
		case s <- records:
		default:
			v.logger.Warn("ens subscription channel full, dropping message")
		}
	}
}

func (v *Verifier) ReverseResolve(ctx context.Context, address gethcommon.Address) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, contractQueryTimeout)
	defer cancel()

	rpcClient, err := dialRPC(ctx, v.rpcEndpoint)
	if err != nil {
		return "", err
	}

	defer rpcClient.Close()

	return ens.ReverseResolve(contextBackend{
		ContractBackend: ethclient.NewClient(rpcClient),
		ctx:             ctx,
	}, address)
}

// IsMissingReverseRecord reports definitive absence from go-ens. The
// dependency uses plain errors for these outcomes. RPC errors carry a code.
func IsMissingReverseRecord(err error) bool {
	var rpcErr rpc.Error
	if err == nil || errors.As(err, &rpcErr) {
		return false
	}
	return err.Error() == "no resolution" || err.Error() == "not a resolver"
}

// isNameWithoutRecords reports go-ens finding no owner or no resolver for the
// name, which is an answer from the chain.
func isNameWithoutRecords(err error) bool {
	var rpcErr rpc.Error
	if err == nil || errors.As(err, &rpcErr) {
		return false
	}
	return err.Error() == "unregistered name" || err.Error() == "no resolver"
}

// contextBackend supplies a lookup context to go-ens, which makes its contract
// calls with nil call options.
type contextBackend struct {
	bind.ContractBackend
	ctx context.Context
}

func (b contextBackend) CallContract(_ context.Context, call ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return b.ContractBackend.CallContract(b.ctx, call, blockNumber)
}

func (b contextBackend) CodeAt(_ context.Context, address gethcommon.Address, blockNumber *big.Int) ([]byte, error) {
	return b.ContractBackend.CodeAt(b.ctx, address, blockNumber)
}

// dialRPC connects to endpoint with the HTTP client of status-go's other RPC
// calls, whose traffic is recorded.
func dialRPC(ctx context.Context, endpoint string) (*rpc.Client, error) {
	return rpc.DialOptions(ctx, endpoint, rpc.WithHTTPClient(&http.Client{Transport: traffic.Transport}))
}

// Verify verifies that a registered ENS name matches the expected public key
func (v *Verifier) verify(ctx context.Context, rpcEndpoint, contractAddress string) error {
	v.logger.Debug("verifying ENS Names")

	// Now in seconds
	now := v.timesource.Now().Unix()
	ensToBeVerified, err := v.persistence.GetENSToBeVerified(uint64(now))
	if err != nil {
		return err
	}
	batch := v.nextBatch(ensToBeVerified)
	if len(batch) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, v.batchTimeout)
	defer cancel()
	go func() {
		defer panics.LogOnPanic()
		select {
		case <-v.quit:
			cancel()
		case <-ctx.Done():
		}
	}()

	var ethClient *ethclient.Client
	if v.chatKeyResolver == nil {
		rpcClient, err := dialRPC(ctx, rpcEndpoint)
		if err != nil {
			return errors.Wrap(err, "failed to dial rpc endpoint")
		}
		defer rpcClient.Close()
		ethClient = ethclient.NewClient(rpcClient)
	}

	// Buffered so that lookups finishing after the timeout never block.
	results := make(chan Response, len(batch))
	// Slots are taken here, in batch order, so contacts' lookups start first.
	lookupSlots := make(chan struct{}, maxConcurrentLookups)
	started := make(map[string]bool, len(batch))
dispatch:
	for _, r := range batch {
		select {
		case lookupSlots <- struct{}{}:
		case <-ctx.Done():
			break dispatch
		case <-v.quit:
			return nil
		}
		v.logger.Debug("verifying ens name", zap.Any("record", r))
		started[r.PublicKey] = true
		info := Details{PublicKeyString: r.PublicKey[2:], Name: r.Name}
		v.quitWg.Add(1)
		go func() {
			defer panics.LogOnPanic()
			defer v.quitWg.Done()
			defer func() { <-lookupSlots }()
			results <- v.verifyENSName(ctx, info, ethClient)
		}()
	}

	responses := make(map[string]Response)
collect:
	for len(responses) < len(batch) {
		select {
		case r := <-results:
			responses["0x"+r.PublicKeyString] = r
		case <-ctx.Done():
			break collect
		case <-v.quit:
			return nil
		}
	}

	records := v.applyResponses(batch, started, responses, uint64(now))

	updated, err := v.persistence.UpdateRecords(records)
	if err != nil {
		v.logger.Error("failed to update records", zap.Error(err))
		return err
	}

	if len(updated) > 0 {
		v.publish(updated)
	}

	return nil
}

// applyResponses records the outcome of a round. Lookups that failed or did not
// answer in time are retried with backoff; a negative answer from the chain is retried
// negativeAnswerRetries times, then final.
// Records whose lookup never started are left as they are.
func (v *Verifier) applyResponses(batch []*VerificationRecord, started map[string]bool, responses map[string]Response, now uint64) []*VerificationRecord {
	records := make([]*VerificationRecord, 0, len(batch))
	for _, record := range batch {
		details, answered := responses[record.PublicKey]
		if !answered && !started[record.PublicKey] {
			continue
		}
		switch {
		case !answered:
			record.VerificationRetries++
		case details.Error != nil:
			v.logger.Warn("failed to resolve ens name",
				zap.String("name", details.Name),
				zap.String("publicKey", details.PublicKeyString),
				zap.Error(details.Error),
			)
			record.VerificationRetries++
		default:
			record.Verified = details.Verified
			if !record.Verified {
				// The chain answered that the name is not linked to this key. A registration or
				// set-pubkey still being mined, or a lagging node, can change that soon.
				record.VerificationRetries = max(record.VerificationRetries+1, maxRetries-negativeAnswerRetries)
			}
		}
		record.VerifiedAt = now
		record.CalculateNextRetry()
		if answered && details.Error == nil && !record.Verified && !record.failedForGood() {
			record.NextRetry = now + uint64(negativeAnswerRetryAfter.Seconds())
		}

		records = append(records, record)
	}
	return records
}

func (v *Verifier) verifyENSName(ctx context.Context, ensInfo Details, ethclient *ethclient.Client) (response Response) {
	publicKeyStr := ensInfo.PublicKeyString
	ensName := ensInfo.Name
	v.logger.Info("Resolving ENS name", zap.String("name", ensName), zap.String("publicKey", publicKeyStr))
	response = Response{
		Name:            ensName,
		PublicKeyString: publicKeyStr,
		VerifiedAt:      time.Now().Unix(),
	}

	// go-ens indexes contract outputs without checking their length, so a resolver
	// answering with empty data panics. The name is chosen by its claimant.
	defer func() {
		if r := recover(); r != nil {
			response.Verified = false
			response.Error = fmt.Errorf("resolving %q panicked: %v", ensName, r)
		}
	}()

	expectedPubKeyBytes, err := hex.DecodeString(publicKeyStr)
	if err != nil {
		response.Error = err
		return response
	}

	publicKey, err := crypto.UnmarshalPubkey(expectedPubKeyBytes)
	if err != nil {
		response.Error = err
		return response
	}

	if v.chatKeyResolver != nil {
		normalized, err := ensip15.Shared().Normalize(ensName)
		if err != nil || !strings.HasSuffix(normalized, ".eth") {
			response.PublicKey = publicKey
			return response
		}
		chatKey, err := v.chatKeyResolver(ctx, normalized)
		if err != nil {
			response.Error = err
			return response
		}
		response.PublicKey = publicKey
		response.Verified = strings.EqualFold(chatKey, "0x"+publicKeyStr)
		return response
	}

	// Resolve ensName
	resolver, err := ens.NewResolver(contextBackend{ContractBackend: ethclient, ctx: ctx}, ensName)
	if isNameWithoutRecords(err) {
		return response
	}
	if err != nil {
		v.logger.Error("error while creating ENS name resolver", zap.Error(err))
		response.Error = err
		return response
	}
	x, y, err := resolver.PubKey()
	if err != nil {
		v.logger.Error("error while resolving public key from ENS name", zap.Error(err))
		response.Error = err
		return response
	}

	// Assemble the bytes returned for the pubkey
	pubKeyBytes := elliptic.Marshal(crypto.S256(), new(big.Int).SetBytes(x[:]), new(big.Int).SetBytes(y[:]))

	response.PublicKey = publicKey
	response.Verified = bytes.Equal(pubKeyBytes, expectedPubKeyBytes)
	return response
}
