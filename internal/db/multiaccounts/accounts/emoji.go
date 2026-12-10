package accounts

import (
	"strings"
	"unicode/utf8"
)

const (
	// fallbackAccountEmoji replaces an <img> markup emoji whose alt attribute does not give an emoji.
	fallbackAccountEmoji = "👛"

	// maxMarkupEmojiCodePoints bounds the alt attribute taken as an emoji. The longest emoji (ZWJ sequences with
	// skin tones, subdivision flags) take up to 10 code points.
	maxMarkupEmojiCodePoints = 16
)

// normalizeAccountEmoji returns the emoji to store for a wallet account.
//
// Between 2.37 and the switch to the emoji font, desktop stored the Twemoji <img> markup its picker emitted
// instead of the emoji itself, e.g.:
//
//	<img class="emoji" draggable="false" alt="🐟" src="qrc:/assets/twemoji/svg/1f41f.svg" width="18" height="18" style="vertical-align: top">
//
// Migration 1792681635_fix_twemoji_html_in_account_emoji cleaned up the values stored at the time, but devices
// still running such a version keep sending the markup in sync messages and backups. An emoji is never stored as
// markup: it is replaced with the content of the tag's alt attribute, which is the emoji the user picked, or with
// fallbackAccountEmoji when that attribute does not look like an emoji (see isMarkupEmoji). Every other value is
// returned unchanged. Migration 1796928316_refix_twemoji_html_in_account_emoji applies the same rule in SQL.
func normalizeAccountEmoji(emoji string) string {
	if !strings.Contains(emoji, "<img") {
		return emoji
	}

	const altPrefix = `alt="`
	start := strings.Index(emoji, altPrefix)
	if start < 0 {
		return fallbackAccountEmoji
	}
	alt := emoji[start+len(altPrefix):]
	end := strings.Index(alt, `"`)
	if end < 0 || !isMarkupEmoji(alt[:end]) {
		return fallbackAccountEmoji
	}
	return alt[:end]
}

// isMarkupEmoji tells whether the alt attribute of an emoji's <img> markup can be stored as the emoji: it is
// short, has a non-ASCII character and no ASCII letters or markup characters. This rejects text, HTML entities and
// nested markup while keeping keycap emoji such as 1️⃣ or #️⃣.
func isMarkupEmoji(alt string) bool {
	if alt == "" || utf8.RuneCountInString(alt) > maxMarkupEmojiCodePoints {
		return false
	}
	hasNonASCII := false
	for _, r := range alt {
		switch {
		case r >= utf8.RuneSelf:
			hasNonASCII = true
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '<', r == '>', r == '&':
			return false
		}
	}
	return hasNonASCII
}
