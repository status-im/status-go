package common

import (
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/pkg/messaging/types"
)

type MessageConfirmationPersistence interface {
	InsertPendingConfirmation(confirmation *MessageConfirmation) error
	MarkAsConfirmed(dataSyncID []byte, atLeastOne bool) (messageID cryptotypes.HexBytes, err error)
	MarkAsConfirmedFrom(dataSyncID, recipient []byte) (cryptotypes.HexBytes, error)
	// UnconfirmedDataSyncIDs returns the datasync IDs of the message's copies no recipient confirmed yet.
	UnconfirmedDataSyncIDs(messageID []byte) ([][]byte, error)
	// SendAttempts returns how often the message's most attempted unconfirmed copy
	// was sent, and whether any copy is queued in MVDS.
	SendAttempts(messageID []byte) (attempts uint64, queued bool, err error)
	// IsConfirmed reports whether at least one recipient confirmed the message.
	IsConfirmed(messageID []byte) (bool, error)
}

type HashRatchetPersistence interface {
	SaveMessage(groupID []byte, keyID []byte, m *types.ReceivedMessage) error
	GetMessages(keyID []byte) ([]*types.ReceivedMessage, error)
	GetMessagesCountForGroup(groupID []byte) (int, error)
	DeleteMessages(ids [][]byte) error
	DeleteMessagesOlderThan(timestamp int64) error
}

type MessageConfirmation struct {
	// DataSyncID is the ID of the datasync message sent
	DataSyncID []byte
	// MessageID is the message id of the message
	MessageID []byte
	// PublicKey is the compressed receiver public key or installation-scoped peer ID
	PublicKey []byte
	// ConfirmedAt is the unix timestamp in seconds of when the message was confirmed
	ConfirmedAt int64
}
