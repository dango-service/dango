package jellyfin

import (
	"net/url"
	"strconv"
	"strings"
)

// QueryOption configures query parameters for library queries.
type QueryOption func(*url.Values)

// WithParentID filters items by their parent folder/view ID.
func WithParentID(parentID string) QueryOption {
	return func(v *url.Values) {
		if trimmed := strings.TrimSpace(parentID); trimmed != "" {
			v.Set("parentId", trimmed)
		}
	}
}

// WithIncludeItemTypes filters items by types (e.g. "Series", "Episode", "Movie").
func WithIncludeItemTypes(types ...string) QueryOption {
	return func(v *url.Values) {
		if len(types) > 0 {
			v.Set("includeItemTypes", strings.Join(types, ","))
		}
	}
}

// WithRecursive sets recursive item scanning.
func WithRecursive(recursive bool) QueryOption {
	return func(v *url.Values) {
		if recursive {
			v.Set("recursive", "true")
		} else {
			v.Set("recursive", "false")
		}
	}
}

// WithFilters applies item filters (e.g. "IsPlayed", "IsUnplayed").
func WithFilters(filters ...string) QueryOption {
	return func(v *url.Values) {
		if len(filters) > 0 {
			v.Set("filters", strings.Join(filters, ","))
		}
	}
}

// WithSort sets sorting criteria.
func WithSort(sortBy, sortOrder string) QueryOption {
	return func(v *url.Values) {
		if trimmed := strings.TrimSpace(sortBy); trimmed != "" {
			v.Set("sortBy", trimmed)
		}
		if trimmed := strings.TrimSpace(sortOrder); trimmed != "" {
			v.Set("sortOrder", trimmed)
		}
	}
}

// WithLimit sets the maximum number of items to return.
func WithLimit(limit int) QueryOption {
	return func(v *url.Values) {
		if limit > 0 {
			v.Set("limit", strconv.Itoa(limit))
		}
	}
}

// WithStartIndex sets pagination offset.
func WithStartIndex(startIndex int) QueryOption {
	return func(v *url.Values) {
		if startIndex >= 0 {
			v.Set("startIndex", strconv.Itoa(startIndex))
		}
	}
}

// WithFields sets optional fields to retrieve (e.g. "ProviderIds", "Overview", "Genres", "Tags", "UserData").
func WithFields(fields ...string) QueryOption {
	return func(v *url.Values) {
		if len(fields) > 0 {
			v.Set("fields", strings.Join(fields, ","))
		}
	}
}
