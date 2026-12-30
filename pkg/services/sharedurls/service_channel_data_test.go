package sharedurls

import (
	"testing"

	"github.com/golang/protobuf/proto"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/protocol/protobuf"
)

// A channel link whose data part holds no community data returns an error.
func TestParseCommunityChannelURLWithoutCommunityData(t *testing.T) {
	priv, err := crypto.GenerateKey()
	require.NoError(t, err)
	shortKey, err := serializePublicKey(crypto.CompressPubkey(&priv.PublicKey))
	require.NoError(t, err)

	userData, err := proto.Marshal(&protobuf.User{DisplayName: "user"})
	require.NoError(t, err)
	wrapped, err := proto.Marshal(&protobuf.URLData{Content: userData})
	require.NoError(t, err)
	encoded, err := encodeDataURL(wrapped)
	require.NoError(t, err)

	url := "https://status.app/cc/" + encoded + "#" + shortKey

	_, err = ParseSharedURL(url)
	require.Error(t, err)
}
