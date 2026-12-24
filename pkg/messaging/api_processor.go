package messaging

import (
	"crypto/ecdsa"

	"github.com/waku-org/sds-go-bindings/sds"

	"github.com/status-im/status-go/internal/connection"
	adapters "github.com/status-im/status-go/pkg/messaging/adapters"
	types "github.com/status-im/status-go/pkg/messaging/types"
)

func (a *API) SetSDSAuthorizer(authorizer sds.Authorizer) error {
	return a.core.stack.Reliability.SetSDSAuthorizer(authorizer)
}

func (a *API) RetrieveRawAll() (map[types.ChatFilter][]*types.ReceivedMessage, error) {
	chatFilters, _, err := a.RetrieveRawBatch()
	return chatFilters, err
}

// RetrieveRawBatch is RetrieveRawAll plus a restore function that puts the
// batch back into the receive buffer when the caller fails to process it.
func (a *API) RetrieveRawBatch() (map[types.ChatFilter][]*types.ReceivedMessage, func(), error) {
	transport := a.core.stack.Transport
	filters, err := transport.RetrieveRawAll()
	if err != nil {
		return nil, nil, err
	}
	chatFilters := make(map[types.ChatFilter][]*types.ReceivedMessage)
	for k, v := range filters {
		chatFilters[*adapters.FromTransportFilter(&k)] = adapters.FromWakuMessages(v)
	}
	return chatFilters, func() { transport.RestoreRaw(filters) }, nil
}

func (a *API) HandleReceivedMessages(msg *types.ReceivedMessage) (*types.HandleMessageResponse, error) {
	return a.core.controller.Processor().ProcessMessage(msg)
}

func (a *API) ConfirmMessagesProcessed(ids []string, timestamp uint64) error {
	return a.core.stack.Transport.ConfirmMessagesProcessed(ids, timestamp)
}

// RemoveCommunitySDSChannel deletes the community's SDS state.
func (a *API) RemoveCommunitySDSChannel(communityID string) error {
	return a.core.stack.Reliability.RemoveCommunitySDSChannel(communityID)
}

func (a *API) ConfirmRejectedMessagesProcessed(ids []string, timestamp uint64) error {
	return a.core.stack.Transport.ConfirmRejectedMessagesProcessed(ids, timestamp)
}

func (a *API) CleanMessagesProcessed(timestamp uint64) error {
	return a.core.stack.Transport.CleanMessagesProcessed(timestamp)
}

func (a *API) ClearProcessedMessageIDsCache() error {
	return a.core.stack.Transport.ClearProcessedMessageIDsCache()
}

func (a *API) SetEnvelopeEventsHandler(handler types.EnvelopeEventsHandler) error {
	return a.core.stack.Transport.SetEnvelopeEventsHandler(handler)
}

func (a *API) ReportUserOnline(publicKey *ecdsa.PublicKey, eventTime uint64) {
	a.core.stack.Reliability.ReportPeerOnline(publicKey, eventTime)
}

func (a *API) EncryptionSubscriptions() *types.EncryptionSubscriptions {
	return adapters.FromEncryptionSubscriptions(a.core.stack.Encryption.Subscriptions())
}

// SetInitialConnectionState gives the OS network state known before Start, so
// that a node connecting afterwards can prove a report of no network wrong.
// ConnectionChanged must still be called once started.
func (a *API) SetInitialConnectionState(state connection.State) {
	a.core.deliveryGate.setOSOffline(state.Offline)
}

func (a *API) ConnectionChanged(state connection.State) {
	a.core.connectionChanged(state)
}
