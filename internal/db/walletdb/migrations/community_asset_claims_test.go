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

	type claim struct {
		CommunityID string
		State       int
		Confirmed   bool
	}
	claims := make(map[string]claim)
	rows, err := db.Query(`SELECT address, community_id, state, confirmed FROM community_asset_claims`)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var address string
		var c claim
		require.NoError(t, rows.Scan(&address, &c.CommunityID, &c.State, &c.Confirmed))
		claims[address] = c
	}
	require.NoError(t, rows.Err())
	// An empty community was read from the contract, a missing one never was.
	require.Equal(t, map[string]claim{"0xa": {"0x02aa", 1, true}, "0xb": {"", 0, true}}, claims)
}
