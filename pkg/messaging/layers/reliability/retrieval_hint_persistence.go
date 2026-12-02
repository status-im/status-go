package reliability

// SDSRetrievalHintPersistence stores transport hashes associated with SDS
// message IDs and exposes them for messages retained in SDS history.
// Received-message records track complete unwraps separately and survive history
// eviction for types.StoreMessageRetention from first receipt.
type SDSRetrievalHintPersistence interface {
	SaveSDSRetrievalHints(channelID, messageID string, envelopeHashes [][]byte) error
	LoadSDSRetrievalHints(channelID, messageID string) ([][]byte, error)
	SaveSDSMessageReceived(channelID, messageID string, envelopeHashes [][]byte) error
	IsSDSMessageReceived(channelID, messageID string) (bool, error)
	DeleteExpiredSDSReceivedMessages() error
}
