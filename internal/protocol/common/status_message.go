package common

import (
	"crypto/ecdsa"

	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

// ApplicationLayer is the topmost layer and represents the application message.
type ApplicationLayer struct {
	// Payload after having been unwrapped from the application layer
	Payload   []byte                                   `json:"-"`
	ID        types.HexBytes                           `json:"id"`
	SigPubKey *ecdsa.PublicKey                         `json:"-"`
	Type      protobuf.ApplicationMetadataMessage_Type `json:"-"`
}

// StatusMessage adds application layer on top of the messaging
type StatusMessage struct {
	messagingtypes.Message
	ApplicationLayer       ApplicationLayer `json:"applicationLayer"`
	ApplicationDecodeError error            `json:"-"`
}

// SigPubKey returns the most important signature, from the application layer to transport
func (m *StatusMessage) SigPubKey() *ecdsa.PublicKey {
	if m.ApplicationLayer.SigPubKey != nil {
		return m.ApplicationLayer.SigPubKey
	}

	return m.TransportLayer.SigPubKey
}

func NewStatusMessages(messages []*messagingtypes.Message) []*StatusMessage {
	var statusMessages []*StatusMessage
	for _, m := range messages {
		statusMessage := &StatusMessage{
			Message: *m,
		}
		statusMessage.ApplicationDecodeError = processMessageApplicationLayer(statusMessage)
		statusMessages = append(statusMessages, statusMessage)
	}
	return statusMessages
}

func processMessageApplicationLayer(m *StatusMessage) error {
	layer, err := ParseApplicationLayer(m.EncryptionLayer.Payload)
	if err != nil {
		return err
	}
	m.ApplicationLayer = layer
	return nil
}

// ParseApplicationLayer decodes the application envelope and recovers its signer
// without processing the message.
func ParseApplicationLayer(payload []byte) (ApplicationLayer, error) {
	message, err := protobuf.Unmarshal(payload)
	if err != nil {
		return ApplicationLayer{}, err
	}

	recoveredKey, err := RecoverKey(message)
	if err != nil {
		return ApplicationLayer{}, err
	}

	return ApplicationLayer{
		SigPubKey: recoveredKey,
		ID:        messagingtypes.MessageID(recoveredKey, payload),
		Payload:   message.Payload,
		Type:      message.Type,
	}, nil
}
