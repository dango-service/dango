package simkl

import (
	"net/url"
	"strconv"
	"strings"

	gosimkl "github.com/dango-service/go-simkl"
)

// Redirect IDs are not typed. A TVDB movie number can collide with a TVDB
// series number, so retain the catalog in Location (or the followed final URL).
func redirectMatchesType(response *gosimkl.Response, id int, kind string) bool {
	if response == nil || response.Response == nil {
		return false
	}
	location := response.Header.Get("Location")
	if location == "" && response.Request != nil && response.Request.URL != nil {
		location = response.Request.URL.String()
	}
	parsed, err := url.Parse(location)
	if err != nil {
		return false
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) < 2 || parts[1] != strconv.Itoa(id) {
		return false
	}
	resultType := map[string]string{"movies": "movie", "tv": "tv", "anime": "anime"}[strings.ToLower(parts[0])]
	return resultType != "" && simklResultMatchesType(resultType, kind)
}
