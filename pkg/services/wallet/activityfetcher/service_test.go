package activityfetcher

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/event"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/status-im/status-go/internal/rpc/chain/ethclient"
	mock_ethclient "github.com/status-im/status-go/internal/rpc/chain/ethclient/mock/client/ethclient"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
)

type fakeManager struct {
	release   chan struct{}
	err       error
	calls     atomic.Int32
	fetched   thirdparty.ActivityEntryContainer
	fromBlock uint64
}

func (m *fakeManager) IsChainSupported(chainID uint64) bool { return true }

func (m *fakeManager) FetchActivity(ctx context.Context, chainID uint64, account gethcommon.Address, currentBlock uint64) (thirdparty.ActivityEntryContainer, uint64, error) {
	m.calls.Add(1)
	select {
	case <-ctx.Done():
		return thirdparty.ActivityEntryContainer{}, 0, ctx.Err()
	case <-m.release:
	}
	return m.fetched, m.fromBlock, m.err
}

func (m *fakeManager) GetLastFetchedBlockAndTimestamp(ctx context.Context, chainID uint64, address gethcommon.Address) (*gethrpc.BlockNumber, *time.Time, error) {
	return nil, nil, nil
}

func (m *fakeManager) ClearAll(ctx context.Context) error { return nil }

type fakeEthClientGetter struct {
	client ethclient.EthClientInterface
}

func (g *fakeEthClientGetter) EthClient(chainID uint64) (ethclient.EthClientInterface, error) {
	return g.client, nil
}

func newTestService(t *testing.T, manager *fakeManager) *Service {
	ctrl := gomock.NewController(t)
	client := mock_ethclient.NewMockEthClientInterface(ctrl)
	client.EXPECT().BlockNumber(gomock.Any()).Return(uint64(100), nil).AnyTimes()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	return &Service{
		activityFetcherManager: manager,
		ethClientGetter:        &fakeEthClientGetter{client: client},
		cancelFnMap:            make(map[fetcherID]*fetchRun),
		logger:                 zap.NewNop(),
		ctx:                    ctx,
	}
}

var testKey = FetchKey{Address: gethcommon.HexToAddress("0x1"), ChainID: 10}

func TestFetchAndWaitStartsFetch(t *testing.T) {
	manager := &fakeManager{release: make(chan struct{})}
	close(manager.release)
	s := newTestService(t, manager)

	complete := s.FetchAndWait(context.Background(), []FetchKey{testKey})
	require.True(t, complete[testKey])
	require.EqualValues(t, 1, manager.calls.Load())
}

func TestFetchAndWaitJoinsRunningFetch(t *testing.T) {
	manager := &fakeManager{release: make(chan struct{})}
	s := newTestService(t, manager)

	s.startFetchActivity(s.ctx, fetcherID{account: testKey.Address, chainID: testKey.ChainID})
	require.Eventually(t, func() bool { return manager.calls.Load() == 1 }, time.Second, time.Millisecond)

	go func() {
		time.Sleep(10 * time.Millisecond)
		close(manager.release)
	}()
	complete := s.FetchAndWait(context.Background(), []FetchKey{testKey})
	require.True(t, complete[testKey])
	require.EqualValues(t, 1, manager.calls.Load())
}

func TestFetchAndWaitTimesOut(t *testing.T) {
	manager := &fakeManager{release: make(chan struct{})}
	s := newTestService(t, manager)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	complete := s.FetchAndWait(ctx, []FetchKey{testKey})
	require.False(t, complete[testKey])
	close(manager.release)
}

func TestFetchAndWaitReportsFailure(t *testing.T) {
	manager := &fakeManager{release: make(chan struct{}), err: errors.New("provider down")}
	close(manager.release)
	s := newTestService(t, manager)

	complete := s.FetchAndWait(context.Background(), []FetchKey{testKey})
	require.False(t, complete[testKey])
}

func TestRestartKeepsNewFetch(t *testing.T) {
	manager := &fakeManager{release: make(chan struct{})}
	s := newTestService(t, manager)
	id := fetcherID{account: testKey.Address, chainID: testKey.ChainID}

	s.startFetchActivity(s.ctx, id)
	require.Eventually(t, func() bool { return manager.calls.Load() == 1 }, time.Second, time.Millisecond)
	s.cancelFnMapMutex.RLock()
	first := s.cancelFnMap[id]
	s.cancelFnMapMutex.RUnlock()

	// The cancelled first fetch must not remove or cancel the second one.
	s.startFetchActivity(s.ctx, id)
	s.cancelFnMapMutex.RLock()
	second := s.cancelFnMap[id]
	s.cancelFnMapMutex.RUnlock()
	<-first.done
	require.Eventually(t, func() bool { return manager.calls.Load() == 2 }, time.Second, time.Millisecond)

	close(manager.release)
	<-second.done
	require.NoError(t, second.err)
}

func TestFetchAndWaitNotStarted(t *testing.T) {
	manager := &fakeManager{release: make(chan struct{})}
	s := newTestService(t, manager)
	s.ctx = nil

	complete := s.FetchAndWait(context.Background(), []FetchKey{testKey})
	require.False(t, complete[testKey])
	require.Zero(t, manager.calls.Load())
}

func TestTransfersLeftOutAreAnnounced(t *testing.T) {
	for name, tc := range map[string]struct {
		cursor    string
		fromBlock uint64
		announced bool
	}{
		"all fetched":    {cursor: thirdparty.FetchFromStartCursor, fromBlock: 40},
		"older left out": {cursor: "more", fromBlock: 40, announced: true},
		// The whole history is searched anyway.
		"first fetch": {cursor: "more"},
	} {
		t.Run(name, func(t *testing.T) {
			manager := &fakeManager{release: make(chan struct{}), fetched: thirdparty.ActivityEntryContainer{NextCursor: tc.cursor}, fromBlock: tc.fromBlock}
			close(manager.release)
			s := newTestService(t, manager)
			s.eventFeed = &event.Feed{}
			events := make(chan walletevent.Event, 10)
			defer s.eventFeed.Subscribe(events).Unsubscribe()

			require.NoError(t, s.fetchActivity(context.Background(), testKey.ChainID, testKey.Address))
			if !tc.announced {
				require.Empty(t, events)
				return
			}
			require.Len(t, events, 1)
			require.Equal(t, walletevent.Event{Type: EventActivityTransfersSkipped, ChainID: testKey.ChainID, Accounts: []gethcommon.Address{testKey.Address},
				EventParams: SkippedTransfers{FromBlock: 40, ToBlock: 100}}, <-events)
		})
	}
}
