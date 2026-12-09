package waku

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/waku-org/go-waku/waku/v2/protocol"
	"github.com/waku-org/go-waku/waku/v2/protocol/pb"
	"go.uber.org/zap"

	"github.com/status-im/status-go/pkg/messaging/sdstest"
	"github.com/status-im/status-go/pkg/messaging/waku/common"
)

func TestOnNewEnvelopesRelayDropSkipsRelayKeepsStore(t *testing.T) {
	const topic = "/waku/1/0x01020304/rfc26"
	sdstest.Reset()
	t.Cleanup(sdstest.Reset)
	sdstest.SetRelayDropContentTopics([]string{topic})

	w := &Waku{logger: zap.NewNop(), envelopeCache: newTTLCache()}
	relayed := envelopeWithPayload(topic, []byte("live"))
	require.NoError(t, w.OnNewEnvelopes(relayed, common.RelayedMessageType, false))
	require.Zero(t, w.envelopeCache.Len(), "a dropped relay envelope is not processed")

	stored := envelopeWithPayload(topic, []byte("from-store"))
	require.NoError(t, w.OnNewEnvelopes(stored, common.StoreMessageType, true))
	require.Equal(t, 1, w.envelopeCache.Len(), "a store envelope on the same topic is kept")
}

func envelopeWithPayload(contentTopic string, payload []byte) *protocol.Envelope {
	timestamp := int64(1)
	version := uint32(0)
	return protocol.NewEnvelope(&pb.WakuMessage{
		Payload:      payload,
		ContentTopic: contentTopic,
		Version:      &version,
		Timestamp:    &timestamp,
	}, 1, "/waku/2/rs/16/32")
}
