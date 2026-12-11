package messaging

import (
	"testing"

	"github.com/stretchr/testify/require"

	bindings "github.com/logos-messaging/logos-delivery-go-bindings/pkg/messaging"

	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/messaging/waku"
	"github.com/status-im/status-go/pkg/messaging/waku/fleets"
)

func TestDeliveryConfigUsesTheFleetPreset(t *testing.T) {
	for _, fleet := range []string{fleets.StatusProd, fleets.StatusStaging, "status-go.test"} {
		cfg, err := deliveryConfig(CoreParams{Fleet: fleet, Mode: waku.ModeEdge, DataDir: "/data"})
		require.NoError(t, err)

		require.Equal(t, fleet, cfg.Preset)
		require.Equal(t, bindings.ModeEdge, cfg.Mode)
		want := bindings.Overrides{"reliability": false, "backfill-enabled": false, "configured-store-nodes-only": true, "local-storage-path": "/data"}
		if logOutputSupported {
			want["log-output"] = "stdout"
		}
		require.Equal(t, want, cfg.MessagingOverrides)
	}
}

func TestDeliveryConfigRejectsNoFleet(t *testing.T) {
	_, err := deliveryConfig(CoreParams{})
	require.Error(t, err)
}

func TestDeliveryConfigSetsTheQUICPortOnlyWhenGiven(t *testing.T) {
	cfg, err := deliveryConfig(CoreParams{Fleet: fleets.StatusProd})
	require.NoError(t, err)
	require.NotContains(t, cfg.MessagingOverrides, "quic-port")

	cfg, err = deliveryConfig(CoreParams{Fleet: fleets.StatusProd, WakuConfig: params.WakuV2Config{Port: 30303, UDPPort: 30303, QUICPort: 30304}})
	require.NoError(t, err)
	require.Equal(t, 30304, cfg.MessagingOverrides["quic-port"])
}

func TestDeliveryConfigAdvertisesTheInterfaceIPOnlyWhenAsked(t *testing.T) {
	cfg, err := deliveryConfig(CoreParams{Fleet: fleets.StatusProd})
	require.NoError(t, err)
	require.NotContains(t, cfg.MessagingOverrides, "nat")

	ip, err := interfaceIPv4()
	if err != nil {
		t.Skip("the host has no non-loopback IPv4 address")
	}
	t.Setenv(advertiseInterfaceIPEnv, "1")
	cfg, err = deliveryConfig(CoreParams{Fleet: fleets.StatusProd})
	require.NoError(t, err)
	require.Equal(t, "extip:"+ip.String(), cfg.MessagingOverrides["nat"])
}

func TestDeliveryConfigLogsToTheLogFile(t *testing.T) {
	cfg, err := deliveryConfig(CoreParams{Fleet: fleets.StatusProd, LogFile: "/logs/logos-delivery.log"})
	require.NoError(t, err)
	if !logOutputSupported {
		require.NotContains(t, cfg.MessagingOverrides, "log-output")
		return
	}
	require.Equal(t, "/logs/logos-delivery.log", cfg.MessagingOverrides["log-output"])

	cfg, err = deliveryConfig(CoreParams{Fleet: fleets.StatusProd})
	require.NoError(t, err)
	require.Equal(t, "stdout", cfg.MessagingOverrides["log-output"])
}

func TestDeliveryConfigSetsTheLogLevel(t *testing.T) {
	for level, want := range map[string]any{"DEBUG": "DEBUG", "trace": "TRACE", "": nil, "VERBOSE": nil} {
		cfg, err := deliveryConfig(CoreParams{Fleet: fleets.StatusProd, LogLevel: level})
		require.NoError(t, err)
		if want == nil {
			require.NotContains(t, cfg.MessagingOverrides, "log-level", level)
		} else {
			require.Equal(t, want, cfg.MessagingOverrides["log-level"], level)
		}
	}
}
