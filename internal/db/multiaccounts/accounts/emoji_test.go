package accounts

import (
	"testing"

	"github.com/stretchr/testify/require"

	accsmanagementtypes "github.com/status-im/status-go/internal/accounts-management/types"
	types "github.com/status-im/status-go/internal/crypto/types"
)

func TestNormalizeAccountEmoji(t *testing.T) {
	cases := []struct {
		name     string
		emoji    string
		expected string
	}{
		{
			name:     "picker markup",
			emoji:    `<img class="emoji" draggable="false" alt="🐟" src="qrc:/assets/twemoji/svg/1f41f.svg" width="18" height="18" style="vertical-align: top">`,
			expected: "🐟",
		},
		{
			name:     "self-closing markup with a trailing space",
			emoji:    `<img class="emoji" draggable="false" alt="🐟" src="qrc:/assets/twemoji/svg/1f41f.svg" width="" height="" style="vertical-align: top"/> `,
			expected: "🐟",
		},
		{
			name:     "multi-codepoint emoji",
			emoji:    `<img class="emoji" draggable="false" alt="✍🏽" src="qrc:/assets/twemoji/svg/270d-1f3fd.svg?72x72" width="18" height="18" style="vertical-align: top">`,
			expected: "✍🏽",
		},
		{
			name:     "alt after src",
			emoji:    `<img src="qrc:/StatusQ/src/assets/twemoji/svg/1f600.svg" alt="😀" class="emoji">`,
			expected: "😀",
		},
		{name: "plain emoji", emoji: "🐟", expected: "🐟"},
		{name: "empty", emoji: "", expected: ""},
		{name: "markup without alt", emoji: `<img src="qrc:/assets/twemoji/svg/1f41f.svg">`, expected: fallbackAccountEmoji},
		{name: "markup with an empty alt", emoji: `<img alt="" src="qrc:/assets/twemoji/svg/1f41f.svg">`, expected: fallbackAccountEmoji},
		{name: "markup with an unterminated alt", emoji: `<img alt="🐟`, expected: fallbackAccountEmoji},
		{name: "markup without twemoji", emoji: `<img alt="🐟" src="https://example.com/x.svg">`, expected: "🐟"},
		{name: "keycap emoji", emoji: `<img alt="1️⃣" src="qrc:/assets/twemoji/svg/31-20e3.svg">`, expected: "1️⃣"},
		{name: "family emoji", emoji: `<img alt="👨‍👩‍👧‍👦" src="qrc:/assets/twemoji/svg/1f468-200d-1f469-200d-1f467-200d-1f466.svg">`, expected: "👨‍👩‍👧‍👦"},
		{name: "text alt", emoji: `<img alt="fish" src="qrc:/assets/twemoji/svg/1f41f.svg">`, expected: fallbackAccountEmoji},
		{name: "entity alt", emoji: `<img alt="&#x1f41f;" src="qrc:/assets/twemoji/svg/1f41f.svg">`, expected: fallbackAccountEmoji},
		{name: "digits alt", emoji: `<img alt="123" src="qrc:/assets/twemoji/svg/1f41f.svg">`, expected: fallbackAccountEmoji},
		{name: "too long alt", emoji: `<img alt="🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟🐟" src="qrc:/assets/twemoji/svg/1f41f.svg">`, expected: fallbackAccountEmoji},
		{name: "plain text emoji is not markup", emoji: "fish", expected: "fish"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.expected, normalizeAccountEmoji(c.emoji))
		})
	}
}

// TestSaveOrUpdateAccountsNormalizesTwemojiHTML covers accounts received from devices that still store the Twemoji
// <img> markup as the emoji (sync messages, backups): they must be saved with the emoji itself.
func TestSaveOrUpdateAccountsNormalizesTwemojiHTML(t *testing.T) {
	db, stop := setupTestDB(t)
	defer stop()

	acc := &accsmanagementtypes.Account{
		Address: types.Address{0x21},
		Type:    accsmanagementtypes.AccountTypeWatch,
		Name:    "Synced",
		Emoji:   `<img class="emoji" draggable="false" alt="🐟" src="qrc:/assets/twemoji/svg/1f41f.svg" width="18" height="18" style="vertical-align: top">`,
	}
	require.NoError(t, db.SaveOrUpdateAccounts([]*accsmanagementtypes.Account{acc}, false))

	dbAcc, err := db.GetAccountByAddress(acc.Address)
	require.NoError(t, err)
	require.Equal(t, "🐟", dbAcc.Emoji)
	require.Equal(t, "🐟", acc.Emoji)
}
