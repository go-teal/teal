package drivers

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"

	"github.com/go-teal/gota/dataframe"
	"github.com/go-teal/gota/series"
	"github.com/go-teal/teal/pkg/configs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"gopkg.in/yaml.v2"
)

// Needs a live ClickHouse server. Point it at a throwaway instance:
//
//	TEAL_TEST_CLICKHOUSE_HOST=127.0.0.1 TEAL_TEST_CLICKHOUSE_PORT=9000 \
//	TEAL_TEST_CLICKHOUSE_USER=default TEAL_TEST_CLICKHOUSE_PASSWORD=tealpass \
//	TEAL_TEST_CLICKHOUSE_DATABASE=default go test -v -race ./pkg/drivers/ -run TestClickHouse
func newTestClickHouseEngine(t *testing.T, poolMaxConns int) *ClickHouseDBEngine {
	t.Helper()

	host := os.Getenv("TEAL_TEST_CLICKHOUSE_HOST")
	if host == "" {
		t.Skip("TEAL_TEST_CLICKHOUSE_HOST is not set, skipping the live ClickHouse test")
	}

	port := 9000
	if value := os.Getenv("TEAL_TEST_CLICKHOUSE_PORT"); value != "" {
		parsed, err := strconv.Atoi(value)
		require.NoError(t, err)
		port = parsed
	}

	database := os.Getenv("TEAL_TEST_CLICKHOUSE_DATABASE")
	if database == "" {
		database = "default"
	}
	user := os.Getenv("TEAL_TEST_CLICKHOUSE_USER")
	if user == "" {
		user = "default"
	}

	raw := fmt.Sprintf(`
name: test
type: clickhouse
config:
  host: %s
  port: %d
  database: %s
  user: %s
  password: %s
  db_sslnmode: disable
  pool_max_conns: %d
`,
		host, port, database, user, os.Getenv("TEAL_TEST_CLICKHOUSE_PASSWORD"), poolMaxConns)

	var connectionConfig configs.DBConnectionConfig
	require.NoError(t, yaml.Unmarshal([]byte(raw), &connectionConfig))

	engine := &ClickHouseDBEngine{dbConnection: &connectionConfig}
	require.NoError(t, engine.Connect())
	t.Cleanup(func() { _ = engine.Close() })

	return engine
}

func TestClickHouseCreateSchemaConcurrent(t *testing.T) {
	const assets = 8

	engine := newTestClickHouseEngine(t, assets)
	schemaName := "teal_test_ch_concurrent_create"

	tx, err := engine.Begin()
	require.NoError(t, err)
	require.NoError(t, engine.Exec(tx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", quoteClickHouseIdentifier(schemaName))))
	require.NoError(t, engine.Commit(tx))

	errs := make([]error, assets)
	var wg sync.WaitGroup
	start := make(chan struct{})

	for i := range assets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start

			tx, err := engine.Begin()
			if err != nil {
				errs[i] = err
				return
			}

			if !engine.CheckSchemaExists(tx, schemaName+".some_model") {
				if err := engine.CreateSchema(tx, schemaName); err != nil {
					errs[i] = err
					_ = engine.Rollback(tx)
					return
				}
			}
			errs[i] = engine.Commit(tx)
		}()
	}

	close(start)
	wg.Wait()

	for i, err := range errs {
		assert.NoError(t, err, "asset %d failed to get the database created", i)
	}

	tx, err = engine.Begin()
	require.NoError(t, err)
	assert.True(t, engine.CheckSchemaExists(tx, schemaName+".some_model"))
	require.NoError(t, engine.Exec(tx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", quoteClickHouseIdentifier(schemaName))))
	require.NoError(t, engine.Commit(tx))
}

func TestClickHouseCreateSchemaIsIdempotent(t *testing.T) {
	engine := newTestClickHouseEngine(t, 2)
	schemaName := "teal_test_ch_idempotent_create"

	for range 3 {
		tx, err := engine.Begin()
		require.NoError(t, err)
		require.NoError(t, engine.CreateSchema(tx, schemaName))
		assert.True(t, engine.CheckSchemaExists(tx, schemaName+".some_model"))
		require.NoError(t, engine.Commit(tx))
	}

	tx, err := engine.Begin()
	require.NoError(t, err)
	require.NoError(t, engine.Exec(tx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", quoteClickHouseIdentifier(schemaName))))
	require.NoError(t, engine.Commit(tx))
}

func TestClickHouseLiveLifecycleAndDataFrame(t *testing.T) {
	engine := newTestClickHouseEngine(t, 4)
	schemaName := "teal_test_ch_lifecycle"
	tableName := schemaName + ".orders"
	viewName := schemaName + ".orders_view"

	t.Cleanup(func() {
		tx, err := engine.Begin()
		if err == nil {
			_ = engine.Exec(tx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", quoteClickHouseIdentifier(schemaName)))
			_ = engine.Commit(tx)
		}
	})

	// 1. Clean slate + CreateSchema
	tx, err := engine.Begin()
	require.NoError(t, err)
	require.NoError(t, engine.Exec(tx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", quoteClickHouseIdentifier(schemaName))))
	require.NoError(t, engine.Commit(tx))

	tx, err = engine.Begin()
	require.NoError(t, err)
	assert.False(t, engine.CheckSchemaExists(tx, tableName))
	require.NoError(t, engine.CreateSchema(tx, schemaName))
	assert.True(t, engine.CheckSchemaExists(tx, tableName))
	assert.False(t, engine.CheckTableExists(tx, tableName))
	require.NoError(t, engine.Commit(tx))

	// 2. Generated multi-statement CREATE TABLE AS + CREATE UNIQUE INDEX (matches dwh_sql_model_asset.tmpl)
	tx, err = engine.Begin()
	require.NoError(t, err)
	createSQL := fmt.Sprintf(`
create table %s
as (
	select toInt64(1) as id, 'alpha' as label, toDecimal64(12.50, 2) as amount, true as active
	union all
	select toInt64(2) as id, 'beta' as label, toDecimal64(25.75, 2) as amount, false as active
);
create unique index orders_pkey on %s (id);
`, tableName, tableName)
	require.NoError(t, engine.Exec(tx, createSQL))
	assert.True(t, engine.CheckTableExists(tx, tableName))
	assert.Equal(t, []string{"id", "label", "amount", "active"}, engine.GetListOfFields(tx, tableName))
	require.NoError(t, engine.Commit(tx))

	// 3. Generated multi-statement DELETE + TRUNCATE (matches dwh_sql_model_asset.tmpl)
	tx, err = engine.Begin()
	require.NoError(t, err)
	truncateSQL := fmt.Sprintf("delete from %s where true;\ntruncate table %s;\n", tableName, tableName)
	require.NoError(t, engine.Exec(tx, truncateSQL))
	require.NoError(t, engine.Commit(tx))

	// 4. Generated INSERT INTO ... (cols) (SELECT ...) (matches dwh_sql_model_asset.tmpl)
	tx, err = engine.Begin()
	require.NoError(t, err)
	insertSQL := fmt.Sprintf(`
insert into %s (id, label, amount, active) (
	select toInt64(10) as id, 'gamma' as label, toDecimal64(99.50, 2) as amount, true as active
	union all
	select toInt64(20) as id, 'delta' as label, toDecimal64(100.25, 2) as amount, false as active
)
`, tableName)
	require.NoError(t, engine.Exec(tx, insertSQL))
	require.NoError(t, engine.Commit(tx))

	// 5. Generated CREATE VIEW (matches dwh_sql_model_asset.tmpl)
	tx, err = engine.Begin()
	require.NoError(t, err)
	require.NoError(t, engine.Exec(tx, fmt.Sprintf("create view %s as (select id, label, amount, active from %s)", viewName, tableName)))
	assert.True(t, engine.CheckTableExists(tx, viewName))
	require.NoError(t, engine.Commit(tx))

	// 6. ToDataFrame (Int64, String, Decimal64, Bool)
	df, err := engine.ToDataFrame(fmt.Sprintf("SELECT id, label, amount, active FROM %s ORDER BY id", viewName))
	require.NoError(t, err)
	nRows, nCols := df.Dims()
	assert.Equal(t, 2, nRows)
	assert.Equal(t, 4, nCols)
	assert.Equal(t, []string{"id", "label", "amount", "active"}, df.Names())
	assert.Equal(t, []series.Type{series.Int, series.String, series.Float, series.Bool}, df.Types())

	id0, err := df.Elem(0, 0).Int()
	require.NoError(t, err)
	assert.Equal(t, 10, id0)
	assert.Equal(t, "gamma", df.Elem(0, 1).String())
	assert.InDelta(t, 99.5, df.Elem(0, 2).Float(), 1e-6)
	act0, err := df.Elem(0, 3).Bool()
	require.NoError(t, err)
	assert.True(t, act0)

	// 7. PersistDataFrame with quotes, backslashes, floats, ints, bools
	srcDF := dataframe.New(
		series.New([]int{1, 2}, series.Int, "id"),
		series.New([]string{`o'brien\path`, `plain "quoted"`}, series.String, "name"),
		series.New([]float64{3.14, 2.71}, series.Float, "score"),
		series.New([]bool{true, false}, series.Bool, "active"),
	)
	tx, err = engine.Begin()
	require.NoError(t, err)
	require.NoError(t, engine.PersistDataFrame(tx, "tmp_ch_sample", &srcDF))
	// Idempotent re-creation of the same temp table must succeed.
	require.NoError(t, engine.PersistDataFrame(tx, "tmp_ch_sample", &srcDF))

	var gotName string
	var gotScore float64
	var gotActive bool
	err = tx.(*sql.Tx).QueryRow("SELECT name, score, active FROM tmp_ch_sample WHERE id = 1").Scan(&gotName, &gotScore, &gotActive)
	require.NoError(t, err)
	assert.Equal(t, `o'brien\path`, gotName)
	assert.InDelta(t, 3.14, gotScore, 1e-6)
	assert.True(t, gotActive)
	require.NoError(t, engine.Commit(tx))

	// 8. SimpleTest (exact COUNT_TEST_SQL wrapper from dwh_sql_model_test.tmpl)
	passSQL := fmt.Sprintf("select count(*) as test_count from (select id from %s where id < 0) as teal_test_src having count(*) > 0 limit 1", tableName)
	msg, err := engine.SimpleTest(passSQL)
	require.NoError(t, err)
	assert.Equal(t, "", msg)

	failSQL := fmt.Sprintf("select count(*) as test_count from (select id from %s where id > 0) as teal_test_src having count(*) > 0 limit 1", tableName)
	msg, err = engine.SimpleTest(failSQL)
	require.NoError(t, err)
	assert.Equal(t, "2", msg)

	// 9. OpenTelemetry tracing through GetRawConnection().(*sql.DB)
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	parentCtx, parentSpan := otel.Tracer("test").Start(context.Background(), "parent")
	rawDB := engine.GetRawConnection().(*sql.DB)
	var v uint64
	require.NoError(t, rawDB.QueryRowContext(parentCtx, "SELECT toUInt64(? + 1)", 41).Scan(&v))
	assert.Equal(t, uint64(42), v)
	parentSpan.End()

	spans := exporter.GetSpans()
	require.Len(t, spans, 2, "expected 1 clickhouse.query child span + 1 parent span")
	assert.Equal(t, "clickhouse.query", spans[0].Name)
	assert.Equal(t, parentSpan.SpanContext().SpanID(), spans[0].Parent.SpanID())
}
