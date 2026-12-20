package api

import (
	"encoding/json"
	"strings"

	"github.com/dango-service/dango/internal/model"
)

func readingReviewEventKey(userID, tracker, mediaType, mediaID, title string) string {
	tracker = strings.ToLower(tracker)
	if tracker == "myanimelist" {
		tracker = "mal"
	}
	return strings.Join([]string{userID, tracker, model.ReadingFormatClass(mediaType), strings.ToLower(mediaID), strings.ToLower(title)}, "|")
}

// Required identity and format decisions are not ordinary unlisted catalog misses.
func readingReviewRequiresDecision(scope string) bool {
	var metadata struct {
		SourceID         string `json:"source_media_item_id"`
		IdentityMismatch string `json:"identity_mismatch"`
		CatalogMismatch  string `json:"catalog_mismatch"`
	}
	_ = json.Unmarshal([]byte(scope), &metadata)
	if metadata.CatalogMismatch != "" {
		return true
	}
	// Older releases tagged a missing AniList cross-reference as an identity conflict.
	if malID, ok := strings.CutPrefix(metadata.SourceID, "mal:"); ok && metadata.IdentityMismatch == "AniList has no reading entry linked to the supplied MAL ID "+malID+"; title substitution is not allowed" {
		return false
	}
	return metadata.IdentityMismatch != ""
}
