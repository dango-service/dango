package model

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// LibraryRouteKey is independent of display names and isolated to a connection.
func LibraryRouteKey(provider, connection, library string) string {
	b, _ := json.Marshal([]string{strings.ToLower(provider), connection, library})
	return "library:" + base64.RawURLEncoding.EncodeToString(b)
}

func ParseLibraryRouteKey(key string) (provider, connection, library string, ok bool) {
	if !strings.HasPrefix(key, "library:") {
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(key, "library:"))
	if err != nil {
		return
	}
	var scope []string
	if json.Unmarshal(raw, &scope) != nil || len(scope) != 3 || scope[0] == "" || scope[1] == "" || scope[2] == "" {
		return
	}
	return scope[0], scope[1], scope[2], true
}
