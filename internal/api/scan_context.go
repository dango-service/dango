package api

import "context"

// ScanTrigger identifies who or what initiated a scan or poll operation.
type ScanTrigger string

const (
	TriggerManual    ScanTrigger = "manual"
	TriggerScheduled ScanTrigger = "scheduled"
	TriggerWebhook   ScanTrigger = "webhook"
)

type (
	scanTriggerKey struct{}
	scanNestedKey  struct{}
)

// WithScanTrigger attaches the scan trigger origin to the context.
func WithScanTrigger(ctx context.Context, trigger ScanTrigger) context.Context {
	return context.WithValue(ctx, scanTriggerKey{}, trigger)
}

// ScanTriggerFromContext retrieves the trigger origin or defaults to manual.
func ScanTriggerFromContext(ctx context.Context) ScanTrigger {
	if v, ok := ctx.Value(scanTriggerKey{}).(ScanTrigger); ok {
		return v
	}
	return TriggerManual
}

// WithNestedScan marks an internal sub-pass (e.g. history pass within an active poll).
func WithNestedScan(ctx context.Context, nested bool) context.Context {
	return context.WithValue(ctx, scanNestedKey{}, nested)
}

// IsNestedScan checks whether this scan is an internal sub-pass that should not emit duplicate top-level summaries.
func IsNestedScan(ctx context.Context) bool {
	if v, ok := ctx.Value(scanNestedKey{}).(bool); ok {
		return v
	}
	return false
}
