package messaging

import (
	"context"
	"crypto/ecdsa"

	"github.com/waku-org/sds-go-bindings/sds"

	"github.com/status-im/status-go/pkg/messaging/layers/transport"
	"github.com/status-im/status-go/pkg/messaging/types"
)

func (a *API) SendPublic(ctx context.Context, params types.SendPublicParams) error {
	return a.core.controller.Sender().SendPublic(ctx, params)
}

// EnsureSDSChannel loads persisted state for a channel before periodic sync.
func (a *API) EnsureSDSChannel(channelID string) error {
	return a.core.stack.Reliability.EnsureSDSChannel(channelID)
}

// TickSDS returns sync payloads due for publication.
func (a *API) TickSDS() ([]sds.TickEvent, error) {
	return a.core.stack.Reliability.TickSDS()
}

// SendSDSSync sends a tick-generated metadata payload on the specified topic.
func (a *API) SendSDSSync(ctx context.Context, payload []byte, pubsubTopic, syncTopic string, groupID []byte) error {
	return a.core.controller.Sender().SendSDSSync(ctx, payload, pubsubTopic, syncTopic, groupID)
}

func (a *API) SendPrivate(ctx context.Context, params types.SendPrivateParams) error {
	return a.core.controller.Sender().SendPrivate(ctx, params)
}

// SendAttempts returns how often a reliable message was sent, and whether it is
// still queued.
func (a *API) SendAttempts(messageID []byte) (attempts uint64, queued bool, err error) {
	return a.core.controller.SendAttempts(messageID)
}

// RetryNow sends a queued reliable message again and restarts its backoff. It
// returns false if the message is no longer queued.
func (a *API) RetryNow(messageID []byte) (bool, error) {
	return a.core.controller.RetryNow(messageID)
}

// IsMessageConfirmed reports whether a recipient confirmed a reliable message.
func (a *API) IsMessageConfirmed(messageID []byte) (bool, error) {
	return a.core.controller.IsMessageConfirmed(messageID)
}

func (a *API) SendPrivateHashRatchetKeys(ctx context.Context, recipients []*ecdsa.PublicKey, groupID []byte) error {
	return a.core.controller.Sender().SendPrivateHashRatchetKeys(ctx, recipients, groupID)
}

func (a *API) GetEphemeralKey() (*ecdsa.PrivateKey, error) {
	return a.core.controller.Processor().GetEphemeralKey()
}

func ContactCodeTopic(publicKey *ecdsa.PublicKey) string {
	return transport.ContactCodeTopic(publicKey)
}
