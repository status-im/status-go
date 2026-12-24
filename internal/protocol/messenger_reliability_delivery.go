package protocol

import (
	"errors"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/pkg/messaging/events"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/pubsub"
)

var errSendFailed = errors.New("message could not be sent")

// watchReliabilityDeliveryEvents consumes failed sends of reliable messages, and
// delivery confirmations produced by reliability layers that are not carried in
// MVDS acknowledgements (currently SDS for community messages).
func (m *Messenger) watchReliabilityDeliveryEvents() {
	deliveredSub, unsubscribe := pubsub.Subscribe[events.DeliveredMessage](m.messaging.Publisher(), 100)
	failedSub, unsubscribeFailed := pubsub.Subscribe[events.FailedMessage](m.messaging.Publisher(), 100)

	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		defer unsubscribe()
		defer unsubscribeFailed()

		for {
			select {
			case <-m.quit:
				return
			case failed, ok := <-failedSub:
				if !ok {
					return
				}
				var handler messagingtypes.EnvelopeEventsHandler
				if c := m.config.envelopeEventsConfig; c != nil {
					handler = c.EnvelopeEventsHandler
				}
				m.reportFailedMessages(failed.MessageIDs, errSendFailed, handler)
			case delivered, ok := <-deliveredSub:
				if !ok {
					return
				}

				messageIDs := make([]string, 0, len(delivered.MessageIDs))
				for _, messageID := range delivered.MessageIDs {
					messageIDs = append(messageIDs, cryptotypes.EncodeHex(messageID))
				}
				m.markDeliveredMessageIDs(messageIDs)
			}
		}
	}()
}
