package accounts

import "strings"

// normalizeAccountEmoji returns the emoji to store for a wallet account.
//
// Between 2.37 and the switch to the emoji font, desktop stored the Twemoji <img> markup its picker emitted
// instead of the emoji itself, e.g.:
//
//	<img class="emoji" draggable="false" alt="🐟" src="qrc:/assets/twemoji/svg/1f41f.svg" width="18" height="18" style="vertical-align: top">
//
// Migration 1792681635_fix_twemoji_html_in_account_emoji cleaned up the values stored at the time, but devices
// still running such a version keep sending the markup in sync messages and backups. Such values are replaced
// with the content of the tag's alt attribute, which is the emoji the user picked; the rule matches the
// migration's. Every other value is returned unchanged.
func normalizeAccountEmoji(emoji string) string {
	if !strings.Contains(emoji, "<img") || !strings.Contains(emoji, "/twemoji/") {
		return emoji
	}

	const altPrefix = `alt="`
	start := strings.Index(emoji, altPrefix)
	if start < 0 {
		return emoji
	}
	alt := emoji[start+len(altPrefix):]
	end := strings.Index(alt, `"`)
	if end <= 0 {
		return emoji
	}
	return alt[:end]
}
