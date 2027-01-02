package upload

// maxMessageRunes is the shared cap on operator-visible messages: the
// console's per-camera failure reason and the health reporter's message
// both pass through TruncateMessage, so the two cannot drift apart.
const maxMessageRunes = 200

// TruncateMessage caps s at maxMessageRunes runes. Counting runes rather
// than bytes keeps multi-byte characters whole; a string at or under the
// cap is returned unchanged.
func TruncateMessage(s string) string {
	runes := []rune(s)
	if len(runes) <= maxMessageRunes {
		return s
	}
	return string(runes[:maxMessageRunes])
}
