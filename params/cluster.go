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
	crypto.MustDecodePubkeyString("04dce58510e781c413ddfab0bf388efda43ea7f89670245b528bd25b3cd4310d9d89dba8dc78b12efddfe2689c2693b4c6c4a31a3b1cb4ccab657286a728a6d17a"),
	crypto.MustDecodePubkeyString("040af542e2d53baef0bb8f062ec41363e0e8e892b4da040dba9f21c1983bc547dec9c5233c21f4ae366f35b4593c2cd7093e46cc7159cb912a492ec4f90f6a44ff"),
	crypto.MustDecodePubkeyString("0467ed817d6c478c20918e52088675ed32aab0e9fbaf805c2f720edf8e8f230e3f6743d0157e9adc16bbad2704347f0aec3aac52b7e326d7e7968812a953697008"),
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
