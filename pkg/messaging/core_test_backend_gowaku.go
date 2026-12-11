package messaging

import (
	"time"

	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	wakuprotocol "github.com/waku-org/go-waku/waku/v2/protocol"
	wakupb "github.com/waku-org/go-waku/waku/v2/protocol/pb"

	"github.com/status-im/status-go/pkg/messaging/waku"
	wakucommon "github.com/status-im/status-go/pkg/messaging/waku/common"
)

type goWakuTestBackend struct {
	*waku.Waku
}

func newGoWakuTestBackend() (testBackend, error) {
	w, err := waku.New(nil, &waku.DefaultConfig, zap.NewNop(), &testTimeSource{})
	if err != nil {
		return nil, err
	}
	return goWakuTestBackend{w}, nil
}

func (b goWakuTestBackend) injectStored(envelope SentEnvelope) error {
	now := time.Now().UnixNano()
	env := wakuprotocol.NewEnvelope(&wakupb.WakuMessage{
		Payload:      envelope.Payload,
		ContentTopic: envelope.ContentTopic,
		Version:      proto.Uint32(1),
		Timestamp:    proto.Int64(now),
	}, now, envelope.PubsubTopic)
	return b.OnNewEnvelopes(env, wakucommon.StoreMessageType, true)
}
