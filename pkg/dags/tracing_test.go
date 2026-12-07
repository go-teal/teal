package dags

import (
	"context"
	"errors"
	"testing"

	"github.com/go-teal/teal/pkg/configs"
	"github.com/go-teal/teal/pkg/processing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type stubAsset struct {
	name        string
	upstreams   []string
	downstreams []string
	execFn      func(ctx *processing.TaskContext) (interface{}, error)
}

func (a *stubAsset) Execute(ctx *processing.TaskContext) (interface{}, error) {
	if a.execFn != nil {
		return a.execFn(ctx)
	}
	return "ok", nil
}
func (a *stubAsset) RunTests(_ *processing.TaskContext, _ map[string]processing.ModelTesting) []processing.TestResult {
	return nil
}
func (a *stubAsset) GetUpstreams() []string   { return a.upstreams }
func (a *stubAsset) GetDownstreams() []string { return a.downstreams }
func (a *stubAsset) GetName() string          { return a.name }
func (a *stubAsset) GetDescriptor() any       { return nil }

type stubTest struct {
	name   string
	passed bool
	err    error
}

func (s *stubTest) Execute(ctx *processing.TaskContext) (bool, string, error) {
	if !trace.SpanContextFromContext(ctx.Context()).IsValid() {
		return false, s.name, errors.New("missing span in test context")
	}
	return s.passed, s.name, s.err
}
func (s *stubTest) GetDescriptor() any { return nil }

func setupTestTracer(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})
	return exporter
}

func spanByName(spans tracetest.SpanStubs, name string) *tracetest.SpanStub {
	for i := range spans {
		if spans[i].Name == name {
			return &spans[i]
		}
	}
	return nil
}

func attrMap(s *tracetest.SpanStub) map[string]interface{} {
	m := make(map[string]interface{}, len(s.Attributes))
	for _, a := range s.Attributes {
		m[string(a.Key)] = a.Value.AsInterface()
	}
	return m
}

func TestChannelDag_TracingSuccessWithParentAndRootTests(t *testing.T) {
	exporter := setupTestTracer(t)

	var seenAssetTraceID trace.TraceID
	a1 := &stubAsset{
		name:        "staging.users",
		downstreams: []string{"mart.summary"},
		execFn: func(ctx *processing.TaskContext) (interface{}, error) {
			sc := trace.SpanContextFromContext(ctx.Context())
			seenAssetTraceID = sc.TraceID()
			return "rows", nil
		},
	}
	a2 := &stubAsset{
		name:      "mart.summary",
		upstreams: []string{"staging.users"},
	}

	graph := [][]string{{"staging.users"}, {"mart.summary"}}
	assets := map[string]processing.Asset{
		"staging.users": a1,
		"mart.summary":  a2,
	}
	tests := map[string]processing.ModelTesting{
		"root.row_count": &stubTest{name: "root.row_count", passed: true},
	}

	dag := InitChannelDagWithTests(graph, assets, tests, &configs.Config{Cores: 2}, "analytics").(*ChannelDag)
	wg := dag.Run()

	parentCtx, parentSpan := otel.Tracer("test").Start(context.Background(), "cron.trigger")
	resCh := make(chan map[string]interface{}, 1)
	<-dag.PushContext(parentCtx, "run-1", nil, resCh)
	parentSpan.End()

	dag.Stop()
	wg.Wait()

	spans := exporter.GetSpans()
	dagSpan := spanByName(spans, "teal.dag analytics")
	require.NotNil(t, dagSpan, "expected root teal.dag span")
	assert.Equal(t, parentSpan.SpanContext().TraceID(), dagSpan.SpanContext.TraceID())
	assert.Equal(t, parentSpan.SpanContext().SpanID(), dagSpan.Parent.SpanID())
	assert.Equal(t, "channel", attrMap(dagSpan)["teal.dag.mode"])
	assert.Equal(t, "run-1", attrMap(dagSpan)["teal.task.id"])
	assert.Equal(t, codes.Unset, dagSpan.Status.Code)

	s1 := spanByName(spans, "teal.asset staging.users")
	require.NotNil(t, s1)
	assert.Equal(t, dagSpan.SpanContext.SpanID(), s1.Parent.SpanID())
	assert.Equal(t, dagSpan.SpanContext.TraceID(), seenAssetTraceID)

	s2 := spanByName(spans, "teal.asset mart.summary")
	require.NotNil(t, s2)
	assert.Equal(t, dagSpan.SpanContext.SpanID(), s2.Parent.SpanID())

	rt := spanByName(spans, "teal.test root.row_count")
	require.NotNil(t, rt)
	assert.Equal(t, dagSpan.SpanContext.SpanID(), rt.Parent.SpanID())
	assert.Equal(t, "root", attrMap(rt)["teal.test.scope"])
	assert.Equal(t, "SUCCESS", attrMap(rt)["teal.test.status"])
}

func TestChannelDag_TracingAssetErrorAndSkippedDownstream(t *testing.T) {
	exporter := setupTestTracer(t)

	boom := errors.New("syntax error in SQL")
	a1 := &stubAsset{
		name:        "staging.broken",
		downstreams: []string{"mart.downstream"},
		execFn: func(_ *processing.TaskContext) (interface{}, error) {
			return nil, boom
		},
	}
	a2 := &stubAsset{
		name:      "mart.downstream",
		upstreams: []string{"staging.broken"},
	}

	dag := InitChannelDag(
		[][]string{{"staging.broken"}, {"mart.downstream"}},
		map[string]processing.Asset{"staging.broken": a1, "mart.downstream": a2},
		&configs.Config{Cores: 2},
		"analytics",
	)
	wg := dag.Run()
	<-dag.Push("run-err", nil, make(chan map[string]interface{}, 1))
	dag.Stop()
	wg.Wait()

	spans := exporter.GetSpans()
	dagSpan := spanByName(spans, "teal.dag analytics")
	require.NotNil(t, dagSpan)
	assert.Equal(t, codes.Error, dagSpan.Status.Code)

	broken := spanByName(spans, "teal.asset staging.broken")
	require.NotNil(t, broken)
	assert.Equal(t, codes.Error, broken.Status.Code)
	assert.NotEmpty(t, broken.Events)

	skipped := spanByName(spans, "teal.asset mart.downstream")
	require.NotNil(t, skipped)
	assert.Equal(t, true, attrMap(skipped)["teal.asset.skipped"])
}

func TestDebugDag_Tracing(t *testing.T) {
	exporter := setupTestTracer(t)

	a1 := &stubAsset{name: "staging.ok"}
	dag := InitDebugDag(
		[][]string{{"staging.ok"}},
		map[string]processing.Asset{"staging.ok": a1},
		map[string]processing.ModelTesting{
			"root.check": &stubTest{name: "root.check", passed: false, err: errors.New("1 bad row")},
		},
		&configs.Config{Cores: 1},
		"debug-analytics",
	)

	resCh := make(chan map[string]interface{}, 1)
	<-dag.Push("dbg-1", nil, resCh)

	spans := exporter.GetSpans()
	dagSpan := spanByName(spans, "teal.dag debug-analytics")
	require.NotNil(t, dagSpan)
	assert.Equal(t, "debug", attrMap(dagSpan)["teal.dag.mode"])

	assetSpan := spanByName(spans, "teal.asset staging.ok")
	require.NotNil(t, assetSpan)
	assert.Equal(t, dagSpan.SpanContext.SpanID(), assetSpan.Parent.SpanID())

	rt := spanByName(spans, "teal.test root.check")
	require.NotNil(t, rt)
	assert.Equal(t, codes.Error, rt.Status.Code)
	assert.Equal(t, "FAILED", attrMap(rt)["teal.test.status"])
}
