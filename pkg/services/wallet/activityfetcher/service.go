package activityfetcher

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"go.uber.org/zap"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"

	"github.com/status-im/go-wallet-sdk/pkg/balance/multistandardfetcher"

	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/pkg/pubsub"
	"github.com/status-im/status-go/pkg/services/accounts/accountsevent"
	"github.com/status-im/status-go/pkg/services/networks"
	ac "github.com/status-im/status-go/pkg/services/wallet/activity/common"
	"github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/multistandardbalance"
	"github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
	"github.com/status-im/status-go/pkg/services/wallet/transferdetector"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

// activityFetchInterval is how old the last fetch of an account and chain has
// to be for a change of accounts or networks to fetch it again.
const activityFetchInterval = 10 * time.Minute

const (
	EventActivityFetchComplete        walletevent.EventType = "wallet-activity-fetch-complete"
	EventActivityNewTransfersDetected walletevent.EventType = "wallet-activity-new-transfers-detected"
	// EventActivityTransfersSkipped tells that a later fetch left out the older
	// transfers of its blocks, given as SkippedTransfers.
	EventActivityTransfersSkipped walletevent.EventType = walletevent.InternalEventTypePrefix + "wallet-activity-transfers-skipped"
)

// SkippedTransfers are the parameters of EventActivityTransfersSkipped: the
// blocks of the fetch, both included.
type SkippedTransfers struct {
	FromBlock uint64
	ToBlock   uint64
}

type fetcherID struct {
	account gethcommon.Address
	chainID uint64
}

// FetchKey names the history of one account on one chain.
type FetchKey struct {
	Address gethcommon.Address
	ChainID uint64
}

// fetchRun is one fetch of one fetcherID. done is closed when it ends, err is set before that.
type fetchRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	err    error
}

type Service struct {
	activityFetcherManager ManagerIface
	networksGetter         networks.GetterInterface
	accountsGetter         accounts.AccountsStorage
	ethClientGetter        rpc.EthClientGetter

	networksPublisher             *pubsub.Publisher
	accountsPublisher             *pubsub.Publisher
	multistandardBalancePublisher *pubsub.Publisher
	transferDetectorPublisher     *pubsub.Publisher
	knownTokens                   transferdetector.KnownTokensProvider
	eventFeed                     *event.Feed
	checkRefetchCh                chan bool

	cancelFnMap      map[fetcherID]*fetchRun
	cancelFnMapMutex sync.RWMutex
	ctx              context.Context

	logger          *zap.Logger
	stopCh          chan struct{}
	subscriptions   event.Subscription
	ch              chan walletevent.Event
	targetedFetchCh chan []fetcherID
	causes          *causes
}

func NewService(
	activityFetcherManager ManagerIface,
	networksGetter networks.GetterInterface,
	accountsGetter accounts.AccountsStorage,
	accountsPublisher *pubsub.Publisher,
	ethClientGetter rpc.EthClientGetter,
	eventFeed *event.Feed,
	multistandardBalancePublisher *pubsub.Publisher,
	transferDetectorPublisher *pubsub.Publisher,
	knownTokens transferdetector.KnownTokensProvider,
) *Service {
	logger := logutils.ZapLogger().Named("ActivityFetcher")

	service := &Service{
		activityFetcherManager:        activityFetcherManager,
		networksGetter:                networksGetter,
		accountsGetter:                accountsGetter,
		ethClientGetter:               ethClientGetter,
		networksPublisher:             networksGetter.GetPublisher(),
		accountsPublisher:             accountsPublisher,
		multistandardBalancePublisher: multistandardBalancePublisher,
		transferDetectorPublisher:     transferDetectorPublisher,
		knownTokens:                   knownTokens,
		eventFeed:                     eventFeed,
		checkRefetchCh:                make(chan bool),
		cancelFnMap:                   make(map[fetcherID]*fetchRun),
		targetedFetchCh:               make(chan []fetcherID),
		logger:                        logger,
		ch:                            make(chan walletevent.Event, 100),
	}

	return service
}

func (s *Service) startNetworkWatcher() {
	if s.networksPublisher == nil {
		return
	}

	chNetworkChange, unsubFnNetworkChange := pubsub.Subscribe[networks.EventActiveNetworksChanged](s.networksPublisher, 10)
	go func() {
		defer panics.LogOnPanic()
		defer unsubFnNetworkChange()
		for {
			select {
			case <-s.stopCh:
				return
			case _, ok := <-chNetworkChange:
				if !ok {
					return
				}
				s.triggerRefetch(false)
			}
		}
	}()
}

func (s *Service) startTransactionWatcher() {
	if s.eventFeed == nil {
		return
	}

	s.subscriptions = s.eventFeed.Subscribe(s.ch)
	go func() {
		defer panics.LogOnPanic()
		for {
			select {
			case <-s.stopCh:
				return
			case event, ok := <-s.ch:
				if !ok {
					return
				}
				s.handleWalletEvent(event)
			}
		}
	}()
}

func (s *Service) handleWalletEvent(event walletevent.Event) {
	switch event.Type {
	case pendingtxtracker.EventPendingTransactionStatusChanged:
		var payload pendingtxtracker.StatusChangedPayload
		if err := json.Unmarshal([]byte(event.Message), &payload); err != nil {
			s.logger.Error("Failed to extract transaction status payload", zap.Error(err))
			return
		}

		if payload.Status == ac.Success {
			ids, err := s.buildFetcherIDsFromTransactionStatus(&payload)
			if err != nil {
				s.logger.Error("Failed to build fetcher IDs from transaction status", zap.Error(err))
				return
			}
			s.causes.add(ids...)
		}
	}
}

func (s *Service) startAccountWatcher() {
	if s.accountsPublisher == nil {
		return
	}

	chAdded, unsubFnAdded := pubsub.Subscribe[accountsevent.AccountsAddedEvent](s.accountsPublisher, 10)
	go func() {
		defer panics.LogOnPanic()
		defer unsubFnAdded()
		for {
			select {
			case <-s.stopCh:
				return
			case _, ok := <-chAdded:
				if !ok {
					return
				}
				s.triggerRefetch(false)
			}
		}
	}()

	chRemoved, unsubFnRemoved := pubsub.Subscribe[accountsevent.AccountsRemovedEvent](s.accountsPublisher, 10)
	go func() {
		defer panics.LogOnPanic()
		defer unsubFnRemoved()
		for {
			select {
			case <-s.stopCh:
				return
			case _, ok := <-chRemoved:
				if !ok {
					return
				}
				s.triggerRefetch(false)
			}
		}
	}()
}

// startBalanceChangeWatcher fetches activity when a native balance changes,
// and asks again a failed fetch at the next native balance read. Token balances
// change without a transfer (rebasing tokens), so they are left to transfer
// detection.
func (s *Service) startBalanceChangeWatcher() {
	if s.multistandardBalancePublisher == nil {
		return
	}

	ch, unsub := pubsub.Subscribe[multistandardbalance.EventBalanceFetchFinished](s.multistandardBalancePublisher, 100)
	go func() {
		defer panics.LogOnPanic()
		defer unsub()
		for {
			select {
			case <-s.stopCh:
				return
			case event, ok := <-ch:
				if !ok {
					return
				}
				if event.ResultType != multistandardfetcher.ResultTypeNative {
					continue
				}
				id := fetcherID{account: event.Key.Account, chainID: event.Key.ChainID}
				if event.BalanceChanged && event.OldState.AtBlockNumber != nil {
					s.causes.add(id)
					continue
				}
				s.causes.balanceRead(id)
			}
		}
	}()
}

// startTransferDetectionWatcher fetches activity of the accounts transfer
// detection found a transfer of, and of every account of a range it failed to
// look at.
func (s *Service) startTransferDetectionWatcher() {
	if s.transferDetectorPublisher == nil {
		return
	}

	finishedCh, unsubFinished := pubsub.Subscribe[transferdetector.EventTransferDetectionFinished](s.transferDetectorPublisher, 100)
	failedCh, unsubFailed := pubsub.Subscribe[transferdetector.EventTransferDetectionError](s.transferDetectorPublisher, 100)
	go func() {
		defer panics.LogOnPanic()
		defer unsubFinished()
		defer unsubFailed()
		for {
			select {
			case <-s.stopCh:
				return
			case ev, ok := <-finishedCh:
				if !ok {
					return
				}
				if len(ev.Events) > 0 {
					s.causes.add(transferCauses(ev, s.knownToken(ev.ChainID))...)
				}
			case ev, ok := <-failedCh:
				if !ok {
					return
				}
				s.causes.add(gapCauses(ev)...)
			}
		}
	}()
}

func (s *Service) knownToken(chainID uint64) func(gethcommon.Address) bool {
	known := make(map[gethcommon.Address]struct{})
	if s.knownTokens != nil {
		tokens, err := s.knownTokens.GetTokenContractAddresses(chainID)
		if err != nil {
			s.logger.Error("Failed to get known tokens", zap.Uint64("chainID", chainID), zap.Error(err))
		}
		for _, token := range tokens {
			known[token] = struct{}{}
		}
	}
	return func(token gethcommon.Address) bool {
		_, ok := known[token]
		return ok
	}
}

func (s *Service) Start(ctx context.Context) {
	s.logger.Info("Starting activity fetcher")
	stopCh := make(chan struct{})
	s.stopCh = stopCh
	s.causes = newCauses(func(ids []fetcherID) {
		select {
		case s.targetedFetchCh <- ids:
		case <-stopCh:
		}
	})
	s.cancelFnMapMutex.Lock()
	s.ctx = ctx
	s.cancelFnMapMutex.Unlock()

	s.startNetworkWatcher()
	s.startAccountWatcher()
	s.startTransactionWatcher()
	s.startBalanceChangeWatcher()
	s.startTransferDetectionWatcher()

	go func() {
		defer panics.LogOnPanic()

		for {
			select {
			case <-ctx.Done():
				s.stop()
				return
			case bypassIntervalCheck := <-s.checkRefetchCh:
				s.fetchActivityForAllAccountsAndChains(ctx, !bypassIntervalCheck)
			case ids := <-s.targetedFetchCh:
				s.fetchActivityForSpecificFetcherIDs(ctx, ids)
			}
		}
	}()

	// Initial fetch on service start
	s.triggerRefetch(false)
}

func (s *Service) triggerRefetch(bypassIntervalCheck bool) {
	s.checkRefetchCh <- bypassIntervalCheck
}

func (s *Service) buildFetcherIDsFromTransactionStatus(payload *pendingtxtracker.StatusChangedPayload) ([]fetcherID, error) {
	if payload.SendDetails == nil {
		return s.getDesiredFetcherIDs() // if no send details, fetch for all accounts and chains, this should never happen
	}

	alreadyAdded := make(map[fetcherID]struct{}) // avoid duplicates, in case the tx was sent to the same account and chain
	result := make([]fetcherID, 0)

	addFetcherIDIfNotAlreadyAdded := func(addr gethcommon.Address, chainID uint64) {
		if chainID == 0 || addr == common.ZeroAddress() {
			return
		}
		id := fetcherID{account: addr, chainID: chainID}
		if _, ok := alreadyAdded[id]; !ok {
			alreadyAdded[id] = struct{}{}
			result = append(result, id)
		}
	}

	addFetcherIDOrIDsIfParamsAreEmpty := func(addr gethcommon.Address, chainID uint64) error {
		var (
			addresses []gethcommon.Address
			chainIDs  []uint64
			err       error
		)
		if addr == common.ZeroAddress() {
			addresses, err = s.getCurrentAccountsAddresses()
			if err != nil {
				return err
			}
		} else {
			addresses = []gethcommon.Address{addr}
		}

		if chainID == 0 {
			chainIDs, err = s.getCurrentChainIDs()
			if err != nil {
				return err
			}
		} else {
			chainIDs = []uint64{chainID}
		}

		for _, address := range addresses {
			for _, chainID := range chainIDs {
				addFetcherIDIfNotAlreadyAdded(address, chainID)
			}
		}
		return nil
	}

	err := addFetcherIDOrIDsIfParamsAreEmpty(gethcommon.Address(payload.SendDetails.FromAddress), payload.SendDetails.FromChain)
	if err != nil {
		return nil, err
	}
	err = addFetcherIDOrIDsIfParamsAreEmpty(gethcommon.Address(payload.SendDetails.ToAddress), payload.SendDetails.ToChain)
	if err != nil {
		return nil, err
	}

	return result, nil
}

func (s *Service) fetchActivityForSpecificFetcherIDs(ctx context.Context, ids []fetcherID) {
	for _, id := range ids {
		if !s.activityFetcherManager.IsChainSupported(id.chainID) {
			s.logger.Debug("Activity fetcher does not support chain", zap.Uint64("chainID", id.chainID))
			continue
		}
		s.startFetchActivity(ctx, id)
	}
}

func (s *Service) stop() {
	s.logger.Info("Stopping activity fetcher")

	if s.stopCh != nil {
		close(s.stopCh)
		s.stopCh = nil
	}

	if s.causes != nil {
		s.causes.stop()
	}

	if s.subscriptions != nil {
		s.subscriptions.Unsubscribe()
	}

	s.removeAllCancelFns()
}

func listDiff[T comparable](a, b []T) (onlyA, onlyB, both []T) {
	onlyA = make([]T, 0, len(a))
	onlyB = make([]T, 0, len(b))
	both = make([]T, 0, len(a))

	aMap := make(map[T]struct{}, len(a))
	bMap := make(map[T]struct{}, len(b))

	for _, a := range a {
		aMap[a] = struct{}{}
	}
	for _, b := range b {
		bMap[b] = struct{}{}
	}

	for a := range aMap {
		if _, ok := bMap[a]; ok {
			both = append(both, a)
		} else {
			onlyA = append(onlyA, a)
		}
	}

	for b := range bMap {
		if _, ok := aMap[b]; !ok {
			onlyB = append(onlyB, b)
		}
	}

	return onlyA, onlyB, both
}

func (s *Service) cancelFetcherIDs(fetcherIDs []fetcherID) {
	s.cancelFnMapMutex.Lock()
	defer s.cancelFnMapMutex.Unlock()

	for _, fetcherID := range fetcherIDs {
		if run, ok := s.cancelFnMap[fetcherID]; ok {
			run.cancel()
			delete(s.cancelFnMap, fetcherID)
		}
	}
}

func (s *Service) getCurrentChainIDs() ([]uint64, error) {
	networks, err := s.networksGetter.GetActiveNetworks()
	if err != nil {
		return nil, err
	}
	chainIDs := make([]uint64, 0, len(networks))
	for _, network := range networks {
		chainIDs = append(chainIDs, network.ChainID)
	}
	return chainIDs, nil
}

func (s *Service) getCurrentAccountsAddresses() ([]gethcommon.Address, error) {
	accounts, err := s.accountsGetter.GetWalletAddresses()
	if err != nil {
		return nil, err
	}
	addresses := make([]gethcommon.Address, 0, len(accounts))
	for _, account := range accounts {
		addresses = append(addresses, gethcommon.Address(account))
	}
	return addresses, nil
}

func (s *Service) getDesiredFetcherIDs() ([]fetcherID, error) {
	chainIDs, err := s.getCurrentChainIDs()
	if err != nil {
		return nil, err
	}
	accounts, err := s.getCurrentAccountsAddresses()
	if err != nil {
		return nil, err
	}
	desiredFetcherIDs := make([]fetcherID, 0, len(chainIDs)*len(accounts))
	for _, chainID := range chainIDs {
		for _, account := range accounts {
			desiredFetcherIDs = append(desiredFetcherIDs, fetcherID{account, chainID})
		}
	}
	return desiredFetcherIDs, nil
}

func (s *Service) getRunningFetcherIDs() ([]fetcherID, error) {
	s.cancelFnMapMutex.RLock()
	defer s.cancelFnMapMutex.RUnlock()

	fetcherIDs := make([]fetcherID, 0, len(s.cancelFnMap))
	for fetcherID := range s.cancelFnMap {
		fetcherIDs = append(fetcherIDs, fetcherID)
	}
	return fetcherIDs, nil
}

func (s *Service) fetchActivityForAllAccountsAndChains(ctx context.Context, checkLastTimestamp bool) {
	desiredFetcherIDs, err := s.getDesiredFetcherIDs()
	if err != nil {
		s.logger.Error("Failed to get desired fetcher IDs", zap.Error(err))
		return
	}

	runningFetcherIDs, err := s.getRunningFetcherIDs()
	if err != nil {
		s.logger.Error("Failed to get running fetcher IDs", zap.Error(err))
		return
	}

	idsToAdd, idsToRemove, _ := listDiff(desiredFetcherIDs, runningFetcherIDs)

	// Cancel any fetcherIDs that are no longer in the list
	s.cancelFetcherIDs(idsToRemove)

	// Start fetching activity for all fetcherIDs
	for _, fetcherID := range idsToAdd {
		if !s.activityFetcherManager.IsChainSupported(fetcherID.chainID) {
			s.logger.Debug("Activity fetcher does not support chain", zap.Uint64("chainID", fetcherID.chainID))
			continue
		}

		if checkLastTimestamp {
			_, lastFetchedTimestamp, err := s.activityFetcherManager.GetLastFetchedBlockAndTimestamp(ctx, fetcherID.chainID, fetcherID.account)
			if err != nil {
				s.logger.Error("Failed to get last fetched block and timestamp", zap.Error(err))
				continue
			}

			if lastFetchedTimestamp != nil && time.Since(*lastFetchedTimestamp) < activityFetchInterval {
				s.logger.Debug("Skipping fetch for fetcherID", zap.Uint64("chainID", fetcherID.chainID), zap.String("account", fetcherID.account.Hex()))
				continue
			}
		}

		s.startFetchActivity(ctx, fetcherID)
	}
}

// Upserts the run for a given account and chainID
// If the task is running, it will be cancelled before creating a new one
func (s *Service) upsertCancelFn(ctx context.Context, fetcherID fetcherID) (context.Context, *fetchRun) {
	s.cancelFnMapMutex.Lock()
	defer s.cancelFnMapMutex.Unlock()

	// If the task is running, cancel it before creating a new one
	if run, ok := s.cancelFnMap[fetcherID]; ok {
		run.cancel()
	}
	return s.newRunLocked(ctx, fetcherID)
}

func (s *Service) newRunLocked(ctx context.Context, fetcherID fetcherID) (context.Context, *fetchRun) {
	tmpCtx, cancelFn := context.WithCancel(ctx)
	run := &fetchRun{cancel: cancelFn, done: make(chan struct{})}
	s.cancelFnMap[fetcherID] = run
	return tmpCtx, run
}

// Cancels the run and removes it for a given account and chainID, unless a newer run replaced it
func (s *Service) runAndRemoveCancelFn(fetcherID fetcherID, run *fetchRun) {
	s.cancelFnMapMutex.Lock()
	defer s.cancelFnMapMutex.Unlock()

	run.cancel()
	if current, ok := s.cancelFnMap[fetcherID]; !ok || current != run {
		return
	}
	delete(s.cancelFnMap, fetcherID)

	// Check if all fetchers have completed
	if len(s.cancelFnMap) == 0 {
		s.emitFetchComplete(fetcherID)
	}
}

func (s *Service) emitFetchComplete(fetcherID fetcherID) {
	// Emit event to notify that activity fetch is complete
	// This happens both on initial fetch and periodic fetches
	if s.eventFeed != nil {
		s.eventFeed.Send(walletevent.Event{
			Type:     EventActivityFetchComplete,
			Message:  "{}",
			ChainID:  fetcherID.chainID,
			Accounts: []gethcommon.Address{fetcherID.account},
		})
	}
}

func (s *Service) removeAllCancelFns() {
	s.cancelFnMapMutex.Lock()
	defer s.cancelFnMapMutex.Unlock()

	for fetcherID, run := range s.cancelFnMap {
		run.cancel()
		delete(s.cancelFnMap, fetcherID)
	}
}

// Starts or restarts fetching activity for a given account and chainID
func (s *Service) startFetchActivity(ctx context.Context, fetcherID fetcherID) {
	tmpCtx, run := s.upsertCancelFn(ctx, fetcherID)
	s.runFetch(tmpCtx, fetcherID, run)
}

func (s *Service) runFetch(ctx context.Context, fetcherID fetcherID, run *fetchRun) {
	go func() {
		defer panics.LogOnPanic()
		defer s.runAndRemoveCancelFn(fetcherID, run)
		defer close(run.done)
		run.err = s.fetchActivity(ctx, fetcherID.chainID, fetcherID.account)
		if s.causes == nil || ctx.Err() != nil {
			return
		}
		if run.err != nil {
			s.causes.fetchFailed(fetcherID)
		} else {
			s.causes.fetchSucceeded(fetcherID)
		}
	}()
}

// runningOrNewFetch returns the running fetch of fetcherID, or starts one.
func (s *Service) runningOrNewFetch(fetcherID fetcherID) (*fetchRun, error) {
	s.cancelFnMapMutex.Lock()
	if run, ok := s.cancelFnMap[fetcherID]; ok {
		s.cancelFnMapMutex.Unlock()
		return run, nil
	}
	if s.ctx == nil {
		s.cancelFnMapMutex.Unlock()
		return nil, errors.New("activity fetcher is not started")
	}
	tmpCtx, run := s.newRunLocked(s.ctx, fetcherID)
	s.cancelFnMapMutex.Unlock()

	s.runFetch(tmpCtx, fetcherID, run)
	return run, nil
}

// IsChainSupported reports whether a history provider is available for the chain.
func (s *Service) IsChainSupported(chainID uint64) bool {
	return s.activityFetcherManager.IsChainSupported(chainID)
}

// FetchAndWait fetches new transfers for each key, or waits for the fetch already running, until ctx ends.
// It reports which keys finished a fetch without an error.
func (s *Service) FetchAndWait(ctx context.Context, keys []FetchKey) map[FetchKey]bool {
	runs := make(map[FetchKey]*fetchRun, len(keys))
	for _, key := range keys {
		run, err := s.runningOrNewFetch(fetcherID{account: key.Address, chainID: key.ChainID})
		if err != nil {
			s.logger.Error("Failed to start activity fetch", zap.Error(err))
			continue
		}
		runs[key] = run
	}

	complete := make(map[FetchKey]bool, len(keys))
	for key, run := range runs {
		select {
		case <-ctx.Done():
			return complete
		case <-run.done:
			complete[key] = run.err == nil
		}
	}
	return complete
}

func (s *Service) fetchActivity(ctx context.Context, chainID uint64, account gethcommon.Address) error {

	// Get current block
	ethClient, err := s.ethClientGetter.EthClient(chainID)
	if err != nil {
		s.logger.Error("Failed to get rpc client", zap.Error(err))
		return err
	}
	currentBlock, err := ethClient.BlockNumber(ctx)
	if err != nil {
		s.logger.Error("Failed to get current block", zap.Error(err))
		return err
	}

	container, fromBlock, err := s.activityFetcherManager.FetchActivity(ctx, chainID, account, currentBlock)
	if err != nil {
		s.logger.Error("Failed to fetch activity", zap.Error(err))
		return err
	}
	if len(container.Items) > 0 {
		// at least one new transfer for detected, so trigger a balance refresh
		s.emitNewTransfersDetected(chainID, account, len(container.Items))
	}
	if container.NextCursor != thirdparty.FetchFromStartCursor && fromBlock > 0 {
		s.emit(EventActivityTransfersSkipped, chainID, account, SkippedTransfers{FromBlock: fromBlock, ToBlock: currentBlock})
	}
	return nil
}

func (s *Service) emitNewTransfersDetected(chainID uint64, account gethcommon.Address, count int) {
	s.emit(EventActivityNewTransfersDetected, chainID, account, nil)
}

func (s *Service) emit(eventType walletevent.EventType, chainID uint64, account gethcommon.Address, params any) {
	if s.eventFeed == nil {
		return
	}
	s.eventFeed.Send(walletevent.Event{
		Type:        eventType,
		ChainID:     chainID,
		Accounts:    []gethcommon.Address{account},
		EventParams: params,
	})
}

func (s *Service) RefetchTxHistory() error {
	s.logger.Info("Refetching tx history")

	err := s.activityFetcherManager.ClearAll(context.Background())
	if err != nil {
		return err
	}

	// Trigger a refetch
	s.triggerRefetch(true)

	return nil
}
