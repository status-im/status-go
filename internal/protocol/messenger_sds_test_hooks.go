package protocol

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/pkg/messaging/sdstest"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
)

var errSDSTestHooksDisabled = errors.New("SDS test hooks are disabled")

type CommunitySDSSyncTick struct {
	CommunityID  string `json:"communityId"`
	ContentTopic string `json:"contentTopic"`
	PayloadHash  string `json:"payloadHash"`
}

type communitySDSSyncRecord struct {
	communityID cryptotypes.HexBytes
	payload     []byte
}

func (m *Messenger) TickCommunitySDSSync(ctx context.Context) ([]CommunitySDSSyncTick, error) {
	if err := m.requireSDSTestHooks(); err != nil {
		return nil, err
	}
	ticks := m.sendSDSPeriodicSyncs(ctx)
	if len(ticks) == 0 {
		return nil, errors.New("SDS tick produced no sync")
	}
	return ticks, nil
}

func (m *Messenger) ReplayLastCommunitySDSSync(ctx context.Context) ([]CommunitySDSSyncTick, error) {
	if err := m.requireSDSTestHooks(); err != nil {
		return nil, err
	}
	m.sdsSyncMu.Lock()
	saved := append([]communitySDSSyncRecord(nil), m.lastCommunitySDSSyncs...)
	m.sdsSyncMu.Unlock()
	if len(saved) == 0 {
		return nil, errors.New("no SDS sync to replay")
	}

	ticks := make([]CommunitySDSSyncTick, 0, len(saved))
	for _, record := range saved {
		if err := ctx.Err(); err != nil {
			return ticks, err
		}
		if err := m.sendCommunitySDSSync(ctx, record.communityID, record.payload); err != nil {
			return ticks, err
		}
		ticks = append(ticks, communitySDSSyncTickFrom(record.communityID, record.payload))
	}
	return ticks, nil
}

func (m *Messenger) SetRelayDropContentTopics(topics []string) ([]string, error) {
	if err := m.requireSDSTestHooks(); err != nil {
		return nil, err
	}
	resolved := make([]string, 0, len(topics))
	for _, topic := range topics {
		wire, err := m.relayDropContentTopic(topic)
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, wire)
	}
	sdstest.SetRelayDropContentTopics(resolved)
	return resolved, nil
}

func (m *Messenger) SDSTestState() (sdstest.State, error) {
	if err := m.requireSDSTestHooks(); err != nil {
		return sdstest.State{}, err
	}
	return sdstest.Snapshot(), nil
}

func (m *Messenger) requireSDSTestHooks() error {
	if !sdstest.HooksEnabled() {
		return errSDSTestHooksDisabled
	}
	return nil
}

func (m *Messenger) relayDropContentTopic(topic string) (string, error) {
	if topic == "" {
		return "", errors.New("empty relay drop topic")
	}
	if strings.HasPrefix(topic, "/waku/") {
		return topic, nil
	}
	if m.messaging == nil {
		return "", errors.New("messaging is not started")
	}
	if wire, ok := m.wireContentTopic(topic); ok {
		return wire, nil
	}
	// Channel messages share the community universal content topic.
	if chat, ok := m.allChats.Load(topic); ok && chat.CommunityID != "" {
		community, err := m.communitiesManager.GetByIDString(chat.CommunityID)
		if err != nil {
			return "", err
		}
		if wire, ok := m.wireContentTopic(community.UniversalChatID()); ok {
			return wire, nil
		}
	}
	return "", fmt.Errorf("no chat filter for relay drop topic %q", topic)
}

func (m *Messenger) wireContentTopic(chatID string) (string, bool) {
	filter := m.messaging.ChatFilterByChatID(chatID)
	if filter == nil {
		return "", false
	}
	return wakutypes.BytesToTopic(filter.ContentTopic().Bytes()).ContentTopic(), true
}

func (m *Messenger) rememberCommunitySDSSyncs(records []communitySDSSyncRecord) {
	m.sdsSyncMu.Lock()
	m.lastCommunitySDSSyncs = records
	m.sdsSyncMu.Unlock()
}

func communitySDSSyncTickFrom(communityID cryptotypes.HexBytes, payload []byte) CommunitySDSSyncTick {
	return CommunitySDSSyncTick{
		CommunityID:  communityID.String(),
		ContentTopic: communitySDSSyncTopic(communityID.String()),
		PayloadHash:  cryptotypes.EncodeHex(crypto.Keccak256(payload)),
	}
}
