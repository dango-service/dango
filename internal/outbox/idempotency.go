package outbox

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// GenerateIdempotencyKey calculates a deterministic SHA-256 idempotency key
// for a specific playback progress event to guarantee exactly-once delivery.
func GenerateIdempotencyKey(userID, mediaType, mediaItemID string, season, episode int) string {
	raw := fmt.Sprintf("%s:%s:%s:%d:%d", userID, mediaType, mediaItemID, season, episode)
	hash := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(hash[:])
}

// GenerateObservedIdempotencyKey calculates a deterministic SHA-256 key for a distinct playback occurrence.
func GenerateObservedIdempotencyKey(userID, mediaType, mediaItemID string, season, episode int, sourceKey string) string {
	if sourceKey == "" {
		return GenerateIdempotencyKey(userID, mediaType, mediaItemID, season, episode)
	}
	raw := fmt.Sprintf("%s:%s:%s:%d:%d:%s", userID, mediaType, mediaItemID, season, episode, sourceKey)
	hash := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(hash[:])
}
