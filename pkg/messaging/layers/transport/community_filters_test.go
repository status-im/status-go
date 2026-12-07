package transport

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/pkg/messaging/waku/types"
)

type subscriptionsAPI struct {
	subscribed map[types.TopicSubscription]bool
}

func (a *subscriptionsAPI) Send(context.Context, string, string, []byte, bool, *int) ([]byte, error) {
	return nil, nil
}

func (a *subscriptionsAPI) SubscribeEnvelopeEvents(chan<- types.EnvelopeEvent) types.Subscription {
	return nil
}

func (a *subscriptionsAPI) Subscribe(_ context.Context, pubsubTopic string, contentTopics []types.TopicType) error {
	for _, topic := range contentTopics {
		a.subscribed[types.TopicSubscription{PubsubTopic: pubsubTopic, ContentTopic: topic}] = true
	}
	return nil
}

func (a *subscriptionsAPI) Unsubscribe(_ context.Context, pubsubTopic string, contentTopics []types.TopicType) error {
	for _, topic := range contentTopics {
		delete(a.subscribed, types.TopicSubscription{PubsubTopic: pubsubTopic, ContentTopic: topic})
	}
	return nil
}

func TestReinitializedCommunityFiltersAreUnsubscribedOnRemoval(t *testing.T) {
	identity, err := crypto.GenerateKey()
	require.NoError(t, err)
	filters, err := NewFiltersManager(newTestKeysPersistence(), identity, zap.NewNop())
	require.NoError(t, err)
	api := &subscriptionsAPI{subscribed: make(map[types.TopicSubscription]bool)}
	tr := &Transport{filters: filters, subs: newFilterSubscriptions(api, zap.NewNop())}

	communityKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	community := []CommunityFilterToInitialize{{PrivKey: communityKey}}

	first, err := tr.InitCommunityFilters(community)
	require.NoError(t, err)
	require.NotEmpty(t, api.subscribed)

	second, err := tr.InitCommunityFilters(community)
	require.NoError(t, err)
	require.ElementsMatch(t, first, second, "a retried init reuses the community's filters")

	require.NoError(t, tr.RemoveFilters(tr.Filters()))
	require.Empty(t, tr.Filters())
	require.Empty(t, api.subscribed, "removing the community's filters unsubscribes their topics")
}
