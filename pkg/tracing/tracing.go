package tracing

import (
	"unicode/utf8"

	"github.com/go-teal/teal/pkg/configs"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

// InstrumentationName is the OpenTelemetry instrumentation scope name used by teal.
const InstrumentationName = "github.com/go-teal/teal"

// DefaultMaxSQLBytes caps SQL statements stored in span attributes so large
// ETL queries do not bloat trace payloads.
const DefaultMaxSQLBytes = 4096

// Tracer returns the package-scoped OpenTelemetry tracer from the global
// TracerProvider. When no TracerProvider is configured by the host
// application, OpenTelemetry returns a zero-cost no-op tracer.
func Tracer() trace.Tracer {
	return otel.Tracer(
		InstrumentationName,
		trace.WithInstrumentationVersion(configs.TEAL_VERSION),
	)
}

// TruncateSQL trims sql to at most maxBytes valid UTF-8 bytes, appending "..."
// when truncated. Non-positive maxBytes falls back to DefaultMaxSQLBytes.
func TruncateSQL(sql string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxSQLBytes
	}
	if len(sql) <= maxBytes {
		return sql
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(sql[cut]) {
		cut--
	}
	return sql[:cut] + ellipsis
}
