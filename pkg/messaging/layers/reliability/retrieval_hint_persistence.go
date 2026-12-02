package reliability

// SDSRetrievalHintPersistence stores transport hashes associated with SDS
// message IDs and exposes them for messages retained in SDS history.
type SDSRetrievalHintPersistence interface {
	SaveSDSRetrievalHints(channelID, messageID string, envelopeHashes [][]byte) error
	LoadSDSRetrievalHints(channelID, messageID string) ([][]byte, error)
}
