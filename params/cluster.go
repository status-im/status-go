package params

import (
	"crypto/ecdsa"
	"encoding/json"
	"os"

	pkgerrors "github.com/pkg/errors"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/pkg/messaging/waku/fleets"
)

// Fleet names. The fleet definitions now live in pkg/messaging/waku/fleets,
// behind the Waku layer. These constants and the helpers below are thin
// re-exports kept for back-compat while callers migrate off params.* (pm#380).
const (
	FleetUndefined     = fleets.Undefined
	FleetStatusStaging = fleets.StatusStaging
	FleetStatusProd    = fleets.StatusProd
	FleetWakuSandbox   = fleets.WakuSandbox
	FleetWakuTest      = fleets.WakuTest
)

// FleetInfo and FleetsMap alias the types now owned by the fleets package.
type FleetInfo = fleets.Info
type FleetsMap = fleets.Map

var defaultPushNotificationServers = []*ecdsa.PublicKey{
	crypto.MustDecodePubkeyString("04b00911ceaa39e9801d4df2cd15a43f539690f125029257bf00da1946c243c1a466ad04db936434cf705820d99b56f72944ff651a1463be730fa5c1bddc7615c0"),
}

// LoadWakuFleetsFromFile replaces the supported fleets with definitions read
// from a JSON file (whose structure must match FleetsMap).
func LoadWakuFleetsFromFile(filepath string) error {
	return fleets.LoadFromFile(filepath)
}

func loadPushFleetsFromFile(filepath string) ([]string, error) {
	file, err := os.Open(filepath)
	if err != nil {
		err = pkgerrors.Wrap(err, "failed to open push notifications json file")
		return nil, err
	}

	defer file.Close()

	var overridePushNotificationsServers []string
	decoder := json.NewDecoder(file)

	err = decoder.Decode(&overridePushNotificationsServers)
	if err != nil {
		err = pkgerrors.Wrap(err, "failed to decode push notifications json file")
		return nil, err
	}

	return overridePushNotificationsServers, err
}

func LoadPushFleetsFromFile(filepath string) error {
	pushNotifications, err := loadPushFleetsFromFile(filepath)
	if err != nil {
		return err
	}

	defaultPushNotificationServers = make([]*ecdsa.PublicKey, len(pushNotifications))
	for i, pushNotification := range pushNotifications {
		publicKey, err := crypto.DecodePubkeyString(pushNotification)
		if err != nil {
			return err
		}
		defaultPushNotificationServers[i] = publicKey
	}

	return nil
}

func DefaultClusterID(fleet string) uint16 {
	return fleets.ClusterID(fleet)
}

func IsFleetSupported(fleet string) bool {
	return fleets.IsSupported(fleet)
}

func GetSupportedFleets() FleetsMap {
	return fleets.Supported()
}

func DefaultPushNotificationServers() []*ecdsa.PublicKey {
	servers := make([]*ecdsa.PublicKey, len(defaultPushNotificationServers))
	copy(servers, defaultPushNotificationServers)
	return servers
}

func DefaultClusterConfig(fleet string) ClusterConfig {
	return ClusterConfig{
		Enabled: true,
		Fleet:   fleet,
	}
}
