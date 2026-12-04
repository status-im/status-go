package protocol

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCollapsedCommunityCategoriesReadsLegacyRows(t *testing.T) {
	db, err := openTestDB()
	require.NoError(t, err)
	defer db.Close()

	_, err = db.Exec("INSERT INTO collapsed_community_categories(community_id, category_id) VALUES (?, ?)",
		"community-id", "category-id")
	require.NoError(t, err)

	messenger := &Messenger{persistence: newSQLitePersistence(db)}
	categories, err := messenger.CollapsedCommunityCategories()
	require.NoError(t, err)
	require.Equal(t, []CollapsedCommunityCategory{{CommunityID: "community-id", CategoryID: "category-id"}}, categories)

	var threadTableCount int
	err = db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'collapsed_chat_threads'").
		Scan(&threadTableCount)
	require.NoError(t, err)
	require.Zero(t, threadTableCount)
}
