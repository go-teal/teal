package drivers

import (
	"context"
	"errors"

	"github.com/go-teal/teal/pkg/tracing"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type pgxSpanKey struct{}

// pgxTracer implements pgx.QueryTracer using the global OpenTelemetry
// TracerProvider. It only starts child spans when the incoming context already
// carries a valid active span, avoiding orphan spans from background driver
// calls while tracing context-aware callers (such as raw Go assets).
type pgxTracer struct {
	dbName string
}

func newPgxTracer(dbName string) *pgxTracer {
	return &pgxTracer{dbName: dbName}
}

func (t *pgxTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	attrs := []attribute.KeyValue{
		attribute.String("db.system.name", "postgresql"),
		attribute.String("db.system", "postgresql"),
		attribute.String("db.query.text", tracing.TruncateSQL(data.SQL, tracing.DefaultMaxSQLBytes)),
	}
	if t.dbName != "" {
		attrs = append(attrs, attribute.String("db.namespace", t.dbName))
	}
	ctx, span := tracing.Tracer().Start(
		ctx,
		"pgx.query",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
	return context.WithValue(ctx, pgxSpanKey{}, span)
}

func (t *pgxTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	span, ok := ctx.Value(pgxSpanKey{}).(trace.Span)
	if !ok || span == nil {
		return
	}
	if data.Err != nil && !errors.Is(data.Err, pgx.ErrNoRows) {
		span.RecordError(data.Err)
		span.SetStatus(codes.Error, data.Err.Error())
	}
	span.End()
}
