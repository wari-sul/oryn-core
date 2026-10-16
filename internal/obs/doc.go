// Package obs holds the metrics registry (histograms and counters in the
// Prometheus text format, no client library). Structured logging helpers
// (slog with tenant_id/conversation_id fields) join it when the core needs them.
package obs
