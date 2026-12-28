package model

import "context"

type syncRequestIDKey struct{}

// WithSyncRequestID attaches a canonical grouping ID shared by all outbox rows
// created from the same incoming request or user action.
func WithSyncRequestID(ctx context.Context, requestID string) context.Context {
	if ctx == nil || requestID == "" {
		return ctx
	}
	return context.WithValue(ctx, syncRequestIDKey{}, requestID)
}

// SyncRequestIDFromContext returns the grouping ID attached to ctx, if any.
func SyncRequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(syncRequestIDKey{}).(string)
	return id
}
