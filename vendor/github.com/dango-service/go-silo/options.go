package silo

import "net/http"

type ClientOption func(*clientOptions)
type clientOptions struct {
	profile string
	http    *http.Client
}

func WithProfile(profileID string) ClientOption {
	return func(o *clientOptions) { o.profile = profileID }
}
func WithHTTPClient(client *http.Client) ClientOption {
	return func(o *clientOptions) { o.http = client }
}
