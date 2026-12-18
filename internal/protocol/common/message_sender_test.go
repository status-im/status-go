package common

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/protocol/protobuf"
)

func TestShouldCommunityMessageBeEncryptedForThreadDeletion(t *testing.T) {
	require.True(t, shouldCommunityMessageBeEncrypted(protobuf.ApplicationMetadataMessage_DELETE_THREAD))
}

// A thread reply is a chat message and a new thread's name travels as thread
// metadata: in an encrypted community both go out under the hash ratchet.
func TestShouldCommunityMessageBeEncryptedForThreadMessages(t *testing.T) {
	require.True(t, shouldCommunityMessageBeEncrypted(protobuf.ApplicationMetadataMessage_CHAT_MESSAGE))
	require.True(t, shouldCommunityMessageBeEncrypted(protobuf.ApplicationMetadataMessage_THREAD_METADATA))
}
