package jellyfin

import "net/http"

// Response wraps http.Response for Jellyfin API calls.
type Response struct {
	*http.Response
}
