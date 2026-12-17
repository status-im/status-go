package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"

	bindata "github.com/status-im/migrate/v4/source/go_bindata"

	"github.com/status-im/status-go/internal/db/sqlite"
)

// Community tokens saved by older versions have to be verified like any other.
func TestSavedCommunityTokensBecomeUnverifiedClaims(t *testing.T) {
	db, err := sqlite.OpenUnecryptedDB(sqlite.InMemoryPath)
	require.NoError(t, err)
	defer db.Close()
	beforeClaims := uint(1787616000)
	require.NoError(t, sqlite.Migrate(db, bindata.Resource(AssetNames(), Asset), sqlite.MigrateOptions{UntilVersion: &beforeClaims}))
	for address, communityID := range map[string]any{"0xa": "0x02aa", "0xb": "", "0xc": nil} {
		_, err := db.Exec(`INSERT INTO tokens (address, name, symbol, decimals, color, network_id, community_id) VALUES (?, 'n', 's', 18, '', 1, ?)`, address, communityID)
		require.NoError(t, err)
	}

	require.NoError(t, Migrate(db, nil))

	var address, communityID string
	var state int
	var confirmed bool
	row := db.QueryRow(`SELECT address, community_id, state, confirmed FROM community_asset_claims`)
	require.NoError(t, row.Scan(&address, &communityID, &state, &confirmed))
	require.Equal(t, "0xa", address)
	require.Equal(t, "0x02aa", communityID)
	require.Equal(t, 1, state)
	require.True(t, confirmed)
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(1) FROM community_asset_claims`).Scan(&count))
	require.Equal(t, 1, count)
}
