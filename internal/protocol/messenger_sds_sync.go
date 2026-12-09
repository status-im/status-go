package protocol

import (
	"context"
	"time"

	"go.uber.org/zap"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/protocol/communities"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability"
	"github.com/status-im/status-go/pkg/messaging/sdstest"
)

// Match nim-sds's default sync interval.
const sdsSyncInterval = 30 * time.Second

func (m *Messenger) startSDSPeriodicSync() {
	if sdstest.HooksEnabled() {
		return
	}
	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-timer.C:
				active := m.messaging.SDSPeriodicSyncContext()
				if active != nil && m.messaging.Online() {
					ctx, cancel := context.WithCancel(m.ctx)
					stop := context.AfterFunc(active, cancel)
					m.sendSDSPeriodicSyncs(ctx)
					stop()
					cancel()
				}
				timer.Reset(sdsSyncInterval)
			}
		}
	}()
}

func (m *Messenger) sendSDSPeriodicSyncs(ctx context.Context) []CommunitySDSSyncTick {
	communities, err := m.communitiesManager.Joined()
	if err != nil {
		m.logger.Error("failed to enumerate communities for SDS sync", zap.Error(err))
		return nil
	}

	routes := make(map[string]cryptotypes.HexBytes, len(communities))
	for _, community := range communities {
		if ctx.Err() != nil {
			return nil
		}
		channelID := reliability.BuildChannelID(community.IDString())
		if err := m.messaging.EnsureSDSChannel(channelID); err != nil {
			m.logger.Warn("failed to ensure SDS channel for periodic sync",
				zap.String("communityID", community.IDString()), zap.Error(err))
			continue
		}
		routes[channelID] = community.ID()
	}

	if ctx.Err() != nil {
		return nil
	}
	events, err := m.messaging.TickSDS()
	if err != nil {
		m.logger.Error("failed to tick SDS periodic sync", zap.Error(err))
	}
	var records []communitySDSSyncRecord
	var ticks []CommunitySDSSyncTick
	for _, event := range events {
		if ctx.Err() != nil {
			break
		}
		communityID, ok := routes[event.ChannelID]
		if !ok {
			m.logger.Debug("skipping SDS sync for inactive community channel",
				zap.String("channelID", event.ChannelID))
			continue
		}
		if event.Error != "" {
			m.logger.Warn("failed to generate SDS sync",
				zap.String("communityID", communityID.String()),
				zap.String("channelID", event.ChannelID),
				zap.String("error", event.Error))
			continue
		}
		if len(event.Payload) == 0 {
			m.logger.Warn("SDS tick returned an empty sync payload",
				zap.String("communityID", communityID.String()),
				zap.String("channelID", event.ChannelID))
			continue
		}
		err := m.sendCommunitySDSSync(ctx, communityID, event.Payload)
		if err != nil && ctx.Err() == nil {
			m.logger.Warn("failed to publish SDS sync",
				zap.String("communityID", communityID.String()), zap.Error(err))
			continue
		}
		if err != nil {
			break
		}
		if !sdstest.HooksEnabled() {
			continue
		}
		payload := append([]byte(nil), event.Payload...)
		records = append(records, communitySDSSyncRecord{communityID: communityID, payload: payload})
		ticks = append(ticks, communitySDSSyncTickFrom(communityID, payload))
	}
	if len(ticks) == 0 {
		return nil
	}
	m.rememberCommunitySDSSyncs(records)
	return ticks
}

func (m *Messenger) sendCommunitySDSSync(ctx context.Context, communityID cryptotypes.HexBytes, payload []byte) error {
	return m.communitiesManager.WithJoinedCommunity(communityID, func(community *communities.Community) error {
		// Public communities expose sync metadata. Encrypted communities use
		// their community-wide key for the shared history.
		var groupID []byte
		if community.Encrypted() {
			groupID = community.ID()
		}
		return m.messaging.SendSDSSync(ctx, payload, community.PubsubTopic(), communitySDSSyncTopic(community.IDString()), groupID)
	})
}
