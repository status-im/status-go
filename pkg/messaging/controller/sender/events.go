package sender

import (
	"crypto/ecdsa"

	"github.com/status-im/status-go/pkg/messaging/layers/encryption/multidevice"
)

type ScheduledReliableSend struct {
	Recipient            *ecdsa.PublicKey
	MessageID            []byte
	ReliabilityMessageID []byte
}

// FailedMessage reports reliable messages that could not be passed to the transport.
type FailedMessage struct {
	MessageIDs [][]byte
}

type SentMessage struct {
	Private                bool
	Recipient              *ecdsa.PublicKey
	RecipientInstallations []*multidevice.Installation
	MessageIDs             [][]byte
}
