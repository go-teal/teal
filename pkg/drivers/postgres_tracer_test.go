package drivers

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestPgxTracer_SkipsOrphanSpansWithoutParent(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	tr := newPgxTracer("analytics_db")
	ctx := tr.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tr.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})

	assert.Empty(t, exporter.GetSpans(), "background calls without an active parent span must not create orphan spans")
}

func TestPgxTracer_EmitsChildSpanWithParent(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	tr := newPgxTracer("analytics_db")
	parentCtx, parentSpan := otel.Tracer("test").Start(context.Background(), "parent")

	// Normal query + ErrNoRows should not mark span as error.
	ctx1 := tr.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{SQL: "SELECT * FROM users WHERE id=$1"})
	tr.TraceQueryEnd(ctx1, nil, pgx.TraceQueryEndData{Err: pgx.ErrNoRows})

	// Real DB error should mark span as error.
	ctx2 := tr.TraceQueryStart(parentCtx, nil, pgx.TraceQueryStartData{SQL: "INSERT INTO broken VALUES (1)"})
	tr.TraceQueryEnd(ctx2, nil, pgx.TraceQueryEndData{Err: errors.New("permission denied")})

	parentSpan.End()

	spans := exporter.GetSpans()
	require.Len(t, spans, 3)

	s1 := spans[0]
	assert.Equal(t, "pgx.query", s1.Name)
	assert.Equal(t, parentSpan.SpanContext().SpanID(), s1.Parent.SpanID())
	assert.Equal(t, codes.Unset, s1.Status.Code)

	s2 := spans[1]
	assert.Equal(t, "pgx.query", s2.Name)
	assert.Equal(t, codes.Error, s2.Status.Code)
	assert.NotEmpty(t, s2.Events)
}
