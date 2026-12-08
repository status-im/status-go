package ens

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"database/sql"
	"encoding/hex"
	"math/big"
	"net/http"
	"sync"
	"time"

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

type Verifier struct {
	online          bool
	persistence     *Persistence
	logger          *zap.Logger
	timesource      timesource.Provider
	subscriptions   []chan []*VerificationRecord
	rpcEndpoint     string
	contractAddress string
	quit            chan struct{}
	quitWg          sync.WaitGroup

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
	}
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

// ENSVerified adds an already verified entry to the ens table
func (v *Verifier) ENSVerified(pk, ensName string, clock uint64) error {

	// Add returns nil if no record was available
	oldRecord, err := v.Add(pk, ensName, clock)
	if err != nil {
		return err
	}

	var record *VerificationRecord

	if oldRecord != nil {
		record = oldRecord
	} else {
		record = &VerificationRecord{PublicKey: pk, Name: ensName, Clock: clock}
	}

	record.VerifiedAt = clock
	record.Verified = true
	records := []*VerificationRecord{record}
	err = v.persistence.UpdateRecords(records)
	if err != nil {
		return err
	}
	v.publish(records)
	return nil
}

func (v *Verifier) GetVerifiedRecord(pk string) (*VerificationRecord, error) {
	return v.persistence.GetVerifiedRecord(pk)
}

func (v *Verifier) Add(pk, ensName string, clock uint64) (*VerificationRecord, error) {
	record := VerificationRecord{PublicKey: pk, Name: ensName, Clock: clock}
	return v.persistence.AddRecord(record)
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
			if !v.online || v.rpcEndpoint == "" || v.contractAddress == "" {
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

	return ens.ReverseResolve(reverseResolverBackend{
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

// go-ens uses nil call options for reverse lookups. Supply the lookup context
// for the registry and resolver calls made through its contract backend.
type reverseResolverBackend struct {
	bind.ContractBackend
	ctx context.Context
}

func (b reverseResolverBackend) CallContract(_ context.Context, call ethereum.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return b.ContractBackend.CallContract(b.ctx, call, blockNumber)
}

func (b reverseResolverBackend) CodeAt(_ context.Context, address gethcommon.Address, blockNumber *big.Int) ([]byte, error) {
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

	var ensDetails []Details

	// Now in seconds
	now := v.timesource.Now().Unix()
	ensToBeVerified, err := v.persistence.GetENSToBeVerified(uint64(now))
	if err != nil {
		return err
	}

	recordsMap := make(map[string]*VerificationRecord)

	for _, r := range ensToBeVerified {
		recordsMap[r.PublicKey] = r
		ensDetails = append(ensDetails, Details{
			PublicKeyString: r.PublicKey[2:],
			Name:            r.Name,
		})
		v.logger.Debug("verifying ens name", zap.Any("record", r))
	}

	ctx, cancel := context.WithTimeout(ctx, contractQueryTimeout)
	defer cancel()

	ch := make(chan Response)
	ensResponse := make(map[string]Response)

	rpcClient, err := dialRPC(ctx, rpcEndpoint)
	if err != nil {
		return errors.Wrap(err, "failed to dial rpc endpoint")
	}

	ethClient := ethclient.NewClient(rpcClient)

	for _, ensInfo := range ensDetails {
		v.quitWg.Add(1)
		go func(info Details) {
			defer panics.LogOnPanic()
			defer v.quitWg.Done()
			select {
			case ch <- v.verifyENSName(info, ethClient):
				return
			case <-ctx.Done():
				return
			case <-v.quit:
				return
			}
		}(ensInfo)
	}

	for range ensDetails {
		r := <-ch
		ensResponse[r.PublicKeyString] = r
	}
	close(ch)

	var records []*VerificationRecord

	for _, details := range ensResponse {
		pk := "0x" + details.PublicKeyString
		record := recordsMap[pk]

		if details.Error == nil {
			record.Verified = details.Verified
			if !record.Verified {
				record.VerificationRetries++
			}
		} else {
			v.logger.Warn("failed to resolve ens name",
				zap.String("name", details.Name),
				zap.String("publicKey", details.PublicKeyString),
				zap.Error(details.Error),
			)
			record.VerificationRetries++
		}
		record.VerifiedAt = uint64(now)
		record.CalculateNextRetry()

		records = append(records, record)
	}

	err = v.persistence.UpdateRecords(records)
	if err != nil {

		v.logger.Error("failed to update records", zap.Error(err))
		return err
	}

	v.publish(records)

	return nil
}

func (v *Verifier) verifyENSName(ensInfo Details, ethclient *ethclient.Client) Response {
	publicKeyStr := ensInfo.PublicKeyString
	ensName := ensInfo.Name
	v.logger.Info("Resolving ENS name", zap.String("name", ensName), zap.String("publicKey", publicKeyStr))
	response := Response{
		Name:            ensName,
		PublicKeyString: publicKeyStr,
		VerifiedAt:      time.Now().Unix(),
	}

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

	// Resolve ensName
	resolver, err := ens.NewResolver(ethclient, ensName)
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
