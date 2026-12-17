package walletevent

import (
	"encoding/json"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
)

// EventType type for event types.
type EventType string

// EventType prefix to be used for internal events.
// These events are not forwarded to the client, they are only used
// within status-go.
const InternalEventTypePrefix = "INT-"

func (t EventType) IsInternal() bool {
	return strings.HasPrefix(string(t), InternalEventTypePrefix)
}

// EventTokenListsUpdated is published on the wallet feed when the token lists
// finish loading/refreshing, so in-process consumers (e.g. the balance
// controller) can react without waiting for a periodic re-fetch. Internal:
// clients learn about token lists via signal.TokenListsUpdated instead.
const EventTokenListsUpdated = EventType(InternalEventTypePrefix + "token-lists-updated")

// EventCommunityAssetClaimed is published on the wallet feed when a received
// token turns out to name a community, which is still to be verified.
const EventCommunityAssetClaimed = EventType(InternalEventTypePrefix + "community-asset-claimed")

// Event is a type for transfer events.
type Event struct {
	Type        EventType        `json:"type"`
	BlockNumber *big.Int         `json:"blockNumber"`
	Accounts    []common.Address `json:"accounts"`
	Message     string           `json:"message"`
	At          int64            `json:"at"`
	ChainID     uint64           `json:"chainId"`
	RequestID   *int             `json:"requestId,omitempty"`
	// For Internal events only, not serialized
	EventParams interface{}
}

func GetPayload[T any](e Event) (*T, error) {
	var payload T
	err := json.Unmarshal([]byte(e.Message), &payload)
	if err != nil {
		return nil, err
	}
	return &payload, nil
}
