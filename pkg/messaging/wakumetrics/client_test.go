package wakumetrics

import (
	"errors"
	"strconv"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/waku-org/go-waku/waku/v2/api/publish"
	wps "github.com/waku-org/go-waku/waku/v2/peerstore"
	v2protocol "github.com/waku-org/go-waku/waku/v2/protocol"
	"github.com/waku-org/go-waku/waku/v2/protocol/pb"

	"github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/messaging/waku"
)

var (
	errTest = errors.New("test error")
)

func createTestClient(t *testing.T) *Client {
	client, err := NewClient(WithPeerID("test-key"))
	require.NoError(t, err)
	require.NoError(t, client.RegisterWithRegistry())

	t.Cleanup(func() {
		require.NoError(t, UnregisterMetrics())
	})

	return client
}

func createTestMessage(pubsubTopic string, contentTopic types.ContentTopic, payload []byte) *types.ReceivedMessage {
	return &types.ReceivedMessage{
		Topic:   contentTopic,
		Payload: payload,
	}
}

func getCounterValue(metric *prometheus.CounterVec, labels ...string) float64 {
	m := metric.WithLabelValues(labels...)
	pb := &dto.Metric{}
	err := m.(prometheus.Metric).Write(pb)
	if err != nil {
		return 0
	}
	return pb.Counter.GetValue()
}

func getGaugeVecValue(metric *prometheus.GaugeVec, labels ...string) float64 {
	m := metric.WithLabelValues(labels...)
	pb := &dto.Metric{}
	err := m.(prometheus.Metric).Write(pb)
	if err != nil {
		return 0
	}
	return pb.Gauge.GetValue()
}

func TestClient_DoubleRegister(t *testing.T) {
	client := createTestClient(t)
	require.Error(t, client.RegisterWithRegistry())
}

func TestClient_PushReceivedMessages(t *testing.T) {
	client := createTestClient(t)

	filter := *types.NewChatFilter(
		&types.ChatFilterConfig{
			PubsubTopic:  "test-pubsub",
			ContentTopic: types.StringToContentTopic("test-content"),
			ChatID:       "test-chat",
		},
	)

	shhMessage := createTestMessage("test-pubsub", types.StringToContentTopic("test-content"), []byte("test-payload"))

	receivedMessages := ReceivedMessages{
		Filter:     filter,
		SHHMessage: shhMessage,
		Messages:   []*types.Message{{}},
	}

	client.PushReceivedMessages(receivedMessages)

	// Verify MessagesReceivedTotal metric
	value := getCounterValue(metrics.MessagesReceivedTotal,
		filter.PubsubTopic(),
		filter.ContentTopic().String(),
		filter.ChatID(),
	)
	require.Equal(t, float64(1), value)
}

func TestClient_StoreFetchesShareReceivedMessagesSeries(t *testing.T) {
	client := createTestClient(t)
	const pubsubTopic = "store-fetch-pubsub"
	const communityID = "test-community"
	contentTopic := types.StringToContentTopic("store-fetch-content")
	fetchIDs := []string{"test-community-store-node-fetch-first", "test-community-store-node-fetch-second"}
	t.Cleanup(func() {
		metrics.MessagesReceivedTotal.DeletePartialMatch(prometheus.Labels{"pubsub_topic": pubsubTopic})
	})

	for _, fetchID := range fetchIDs {
		filter := types.NewChatFilter(&types.ChatFilterConfig{
			ChatID:        fetchID,
			MetricsChatID: communityID,
			PubsubTopic:   pubsubTopic,
			ContentTopic:  contentTopic,
		})
		client.PushReceivedMessages(ReceivedMessages{
			Filter:   *filter,
			Messages: []*types.Message{{}},
		})
	}

	require.Equal(t, float64(2), getCounterValue(metrics.MessagesReceivedTotal, pubsubTopic, contentTopic.String(), communityID))
	for _, fetchID := range fetchIDs {
		require.False(t, metrics.MessagesReceivedTotal.DeleteLabelValues(pubsubTopic, contentTopic.String(), fetchID))
	}
}

func TestClient_PushPeerCountByOrigin(t *testing.T) {
	client := createTestClient(t)

	peerCountByOrigin := map[wps.Origin]uint{
		wps.Discv5:       5,
		wps.Static:       3,
		wps.PeerExchange: 2,
		wps.Unknown:      1,
		wps.DNSDiscovery: 1,
		wps.Rendezvous:   1,
		wps.PeerManager:  1,
	}

	client.PushPeerCountByOrigin(peerCountByOrigin)

	// Verify metrics for each origin
	for origin, expectedCount := range peerCountByOrigin {
		value := getGaugeVecValue(metrics.PeersByOrigin, getOriginString(origin))
		require.Equal(t, float64(expectedCount), value)
	}
}

func TestClient_PushPeerCountByShard(t *testing.T) {
	client := createTestClient(t)

	peerCountByShard := map[uint16]uint{
		1: 5,
		2: 3,
		3: 2,
	}

	client.PushPeerCountByShard(peerCountByShard)

	// Verify metrics for each shard
	for shard, expectedCount := range peerCountByShard {
		value := getGaugeVecValue(metrics.PeersByShard, strconv.FormatUint(uint64(shard), 10))
		require.Equal(t, float64(expectedCount), value)
	}
}

func TestClient_PushErrorSendingEnvelope(t *testing.T) {
	client := createTestClient(t)

	msg := &pb.WakuMessage{
		Payload:      []byte("test-payload"),
		ContentTopic: "test-content",
	}
	envelope := v2protocol.NewEnvelope(msg, 0, "")

	errorSendingEnvelope := waku.ErrorSendingEnvelope{
		SentEnvelope: waku.SentEnvelope{
			Envelope:      envelope,
			PublishMethod: publish.LightPush,
		},
		Error: errTest,
	}

	client.PushErrorSendingEnvelope(errorSendingEnvelope)

	value := getCounterValue(metrics.EnvelopeSentErrors,
		envelope.PubsubTopic(),
		envelope.Message().ContentTopic,
	)
	require.Equal(t, float64(1), value)
}

func TestClient_PushRawMessageByType(t *testing.T) {
	client := createTestClient(t)

	pubsubTopic := "test-pubsub-topic"
	contentTopic := "test-content-topic"
	messageType := "test-message-type"
	client.PushRawMessageByType(pubsubTopic, contentTopic, messageType, 10)

	value := getCounterValue(metrics.RawMessagesSentTotal, messageType, pubsubTopic, contentTopic)
	require.Equal(t, float64(1), value)

	valueBytes := getCounterValue(metrics.RawMessagesSizeBytes, messageType, pubsubTopic, contentTopic)
	require.Equal(t, float64(10), valueBytes)
}
