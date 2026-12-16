package routeexecution

import (
	"context"
	"database/sql"
	"time"

	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/event"

	statusErrors "github.com/status-im/status-go/internal/errors"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/pkg/services/wallet/requests"
	"github.com/status-im/status-go/pkg/services/wallet/responses"
	"github.com/status-im/status-go/pkg/services/wallet/routeexecution/storage"
	"github.com/status-im/status-go/pkg/services/wallet/router"
	"github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor"
	"github.com/status-im/status-go/pkg/services/wallet/token"
	"github.com/status-im/status-go/pkg/services/wallet/transfer"
	"github.com/status-im/status-go/pkg/services/wallet/walletevent"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

const (
	EventRouteExecutionTransactionSent walletevent.EventType = walletevent.InternalEventTypePrefix + "wallet-route-execution-transaction-sent"
)

type Manager struct {
	// The backend session the manager runs in; transaction results are sent in it,
	// also when the work finishes after a logout.
	signalSession      signal.Session
	router             *router.Router
	tokenManager       *token.Manager
	transactionManager *transfer.TransactionManager
	db                 *storage.DB
	eventFeed          *event.Feed
}

func NewManager(walletDB *sql.DB, eventFeed *event.Feed, router *router.Router, tokenManager *token.Manager, transactionManager *transfer.TransactionManager) *Manager {
	return &Manager{
		signalSession:      signal.CurrentSession(),
		router:             router,
		tokenManager:       tokenManager,
		transactionManager: transactionManager,
		db:                 storage.NewDB(walletDB),
		eventFeed:          eventFeed,
	}
}

func (m *Manager) ClearLocalRouteData() {
	m.transactionManager.ClearLocalRouterTransactionsData()
}

func (m *Manager) ReevaluateRouterPath(ctx context.Context, pathTxIdentity *requests.PathTxIdentity) error {
	return m.router.ReevaluateRouterPath(ctx, pathTxIdentity, m.transactionManager.SentApprovalNonceForPath)
}

func (m *Manager) BuildTransactionsFromRoute(ctx context.Context, uuid string) {
	go func() {
		defer panics.LogOnPanic()

		logutils.ZapLogger().Info("BuildTransactionsFromRoute: started", zap.String("uuid", uuid))

		m.router.StopSuggestedRoutesAsyncCalculation()

		var err error
		response := &responses.RouterTransactionsForSigning{
			SendDetails: &responses.SendDetails{
				Uuid: uuid,
			},
		}

		defer func() {
			if err != nil {
				// nothing was built; keep e.g. a placed approval so it isn't sent twice
				if !transfer.RouteNeedsReview(err) {
					m.ClearLocalRouteData()
				}
				err = statusErrors.CreateErrorResponseFromError(err)
				response.SendDetails.ErrorResponse = err.(*statusErrors.ErrorResponse)
			}
			m.signalSession.SendWalletEvent(signal.SignRouterTransactions, response)
		}()

		// the update loop is stopped, so re-estimate stale gas here
		route, routeInputParams := m.router.GetBestRouteForBuild(m.transactionManager.ApprovalPlacedForPath, time.Now())
		if routeInputParams.Uuid != uuid {
			// should never be here
			logutils.ZapLogger().Error("BuildTransactionsFromRoute: cannot resolve route id",
				zap.String("requestedUuid", uuid),
				zap.String("activeRouteUuid", routeInputParams.Uuid),
				zap.Bool("activeRouteMissing", route == nil))
			err = ErrCannotResolveRouteId
			return
		}

		tokenFrom, _ := m.tokenManager.GetTokenByKey(routeInputParams.TokenKey)
		tokenTo, _ := m.tokenManager.GetTokenByKey(routeInputParams.ToTokenKey)

		// re-use path processor input params structure to pass extra params to transaction manager
		var extraParams pathprocessor.ProcessorInputParams
		extraParams, err = m.router.CreateProcessorInputParams(&routeInputParams, tokenFrom, tokenTo, 0)
		if err != nil {
			return
		}

		response.SendDetails.UpdateFields(routeInputParams, routeInputParams.FromChainID, routeInputParams.ToChainID)

		// notify client that sending transactions started (has 3 steps, building txs, signing txs, sending txs)
		m.signalSession.SendWalletEvent(signal.RouterSendingTransactionsStarted, response.SendDetails)

		var fromChainID, toChainID uint64
		response.SigningDetails, fromChainID, toChainID, err = m.transactionManager.BuildTransactionsFromRoute(
			route,
			m.router.GetPathProcessors(),
			&extraParams,
		)
		if err != nil {
			response.SendDetails.UpdateFields(routeInputParams, fromChainID, toChainID)
		}
	}()
}

func (m *Manager) SendRouterTransactionsWithSignatures(ctx context.Context, sendInputParams *requests.RouterSendTransactionsParams) {
	go func() {
		defer panics.LogOnPanic()

		logutils.ZapLogger().Info("SendRouterTransactionsWithSignatures: started", zap.String("uuid", sendInputParams.Uuid))

		var (
			err              error
			routeInputParams requests.RouteInputParams
		)
		response := &responses.RouterSentTransactions{
			SendDetails: &responses.SendDetails{
				Uuid: sendInputParams.Uuid,
			},
		}

		defer func() {
			clearLocalData := true
			// Swap-classified paths (incl. LI.FI bridges) build their main tx only after
			// the approval tx is mined, so keep the local route data until it is sent.
			if m.transactionManager.ApprovalRequiredForSwap() &&
				m.transactionManager.ApprovalPlacedForSwap() &&
				!m.transactionManager.TxPlacedForSwap() {
				clearLocalData = false
			}

			if clearLocalData {
				m.ClearLocalRouteData()
			}

			if err != nil {
				err = statusErrors.CreateErrorResponseFromError(err)
				response.SendDetails.ErrorResponse = err.(*statusErrors.ErrorResponse)
			}
			m.signalSession.SendWalletEvent(signal.RouterTransactionsSent, response)

			event := walletevent.Event{
				Type:        EventRouteExecutionTransactionSent,
				EventParams: response,
			}
			m.eventFeed.Send(event)
		}()

		route, routeInputParams := m.router.GetBestRouteAndAssociatedInputParams()
		if routeInputParams.Uuid != sendInputParams.Uuid {
			logutils.ZapLogger().Error("SendRouterTransactionsWithSignatures: cannot resolve route id",
				zap.String("requestedUuid", sendInputParams.Uuid),
				zap.String("activeRouteUuid", routeInputParams.Uuid),
				zap.Bool("activeRouteMissing", route == nil))
			err = ErrCannotResolveRouteId
			return
		}

		response.SendDetails.UpdateFields(routeInputParams, routeInputParams.FromChainID, routeInputParams.ToChainID)

		fromChainID, toChainID, err := m.transactionManager.ValidateAndAddSignaturesToRouterTransactions(sendInputParams.Signatures)
		if err != nil {
			response.SendDetails.UpdateFields(routeInputParams, fromChainID, toChainID)
			return
		}

		response.SentTransactions, fromChainID, toChainID, err = m.transactionManager.SendRouterTransactions(ctx)
		if err != nil {
			response.SendDetails.UpdateFields(routeInputParams, fromChainID, toChainID)
			logutils.ZapLogger().Error("Error sending router transactions", zap.Error(err))
			// TODO #16556: Handle partially successful Tx sends?
			// Don't return, store whichever transactions were successfully sent
		}

		// don't overwrite err since we want to process it in the deferred function
		var tmpErr error
		routerTransactions := m.transactionManager.GetRouterTransactions()
		routeData := wallettypes.NewRouteData(&routeInputParams, routerTransactions)
		tmpErr = m.db.PutRouteData(routeData)
		if tmpErr != nil {
			logutils.ZapLogger().Error("Error storing route data", zap.Error(tmpErr))
		}
	}()
}
