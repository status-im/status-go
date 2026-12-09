package ext

import (
	"context"

	"github.com/status-im/status-go/internal/protocol"
	"github.com/status-im/status-go/pkg/messaging/sdstest"
)

func (api *PublicAPI) TickCommunitySDSSync(ctx context.Context) ([]protocol.CommunitySDSSyncTick, error) {
	return api.service.messenger.TickCommunitySDSSync(ctx)
}

func (api *PublicAPI) ReplayLastCommunitySDSSync(ctx context.Context) ([]protocol.CommunitySDSSyncTick, error) {
	return api.service.messenger.ReplayLastCommunitySDSSync(ctx)
}

func (api *PublicAPI) SetRelayDropContentTopics(topics []string) ([]string, error) {
	return api.service.messenger.SetRelayDropContentTopics(topics)
}

// SdsTestState is wakuext_sdsTestState. geth lowercases only the first letter.
func (api *PublicAPI) SdsTestState() (sdstest.State, error) {
	return api.service.messenger.SDSTestState()
}
