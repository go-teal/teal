package drivers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/go-teal/gota/series"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestClickHouseFactoryRegistration(t *testing.T) {
	cfg := unmarshalDBConfig(t, `
name: analytics_ch
type: clickhouse
config:
  host: 127.0.0.1
  port: 9000
  database: default
  user: default
  password: secret
`)

	drv, err := EstablishDBConnection(&cfg)
	require.NoError(t, err)
	require.IsType(t, &ClickHouseDBEngine{}, drv)
}

func TestClickHouseBuildOptionsDefaultsAndExtraParams(t *testing.T) {
	t.Run("native defaults", func(t *testing.T) {
		cfg := unmarshalDBConfig(t, `
name: ch
type: clickhouse
config:
  password: secret
  pool_max_conns: 12
  extraParams:
    - name: compression
      value: lz4
    - name: dial_timeout
      value: 10s
    - name: read_timeout
      value: 30s
    - name: table_engine
      value: ReplacingMergeTree()
    - name: max_execution_time
      value: "60"
    - name: async_insert
      value: "true"
`)
		engine := &ClickHouseDBEngine{dbConnection: &cfg}
		opts, tableEngine, err := engine.buildClickHouseOptions()
		require.NoError(t, err)

		assert.Equal(t, clickhouse.Native, opts.Protocol)
		assert.Equal(t, []string{"127.0.0.1:9000"}, opts.Addr)
		assert.Equal(t, "default", opts.Auth.Username)
		assert.Equal(t, "default", opts.Auth.Database)
		assert.Equal(t, "secret", opts.Auth.Password)
		assert.Equal(t, 12, opts.MaxOpenConns)
		assert.Nil(t, opts.TLS)
		require.NotNil(t, opts.Compression)
		assert.Equal(t, clickhouse.CompressionLZ4, opts.Compression.Method)
		assert.Equal(t, 10*time.Second, opts.DialTimeout)
		assert.Equal(t, 30*time.Second, opts.ReadTimeout)
		assert.Equal(t, "ReplacingMergeTree()", tableEngine)
		assert.Equal(t, int64(60), opts.Settings["max_execution_time"])
		assert.Equal(t, true, opts.Settings["async_insert"])
	})

	t.Run("http protocol default port", func(t *testing.T) {
		cfg := unmarshalDBConfig(t, `
name: ch_http
type: clickhouse
config:
  host: ch.internal
  extraParams:
    - name: protocol
      value: http
`)
		engine := &ClickHouseDBEngine{dbConnection: &cfg}
		opts, tableEngine, err := engine.buildClickHouseOptions()
		require.NoError(t, err)

		assert.Equal(t, clickhouse.HTTP, opts.Protocol)
		assert.Equal(t, []string{"ch.internal:8123"}, opts.Addr)
		assert.Equal(t, defaultClickHouseTableEngine, tableEngine)
	})
}

func TestClickHouseTLSConfig(t *testing.T) {
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "ch.internal"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyBytes, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	caPath := filepath.Join(dir, "ca.pem")
	certPath := filepath.Join(dir, "client.pem")
	keyPath := filepath.Join(dir, "client-key.pem")
	require.NoError(t, os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes}), 0600))
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes}), 0600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0600))

	t.Run("disable returns nil", func(t *testing.T) {
		tlsCfg, err := buildClickHouseTLS("ch.internal", "disable", "", "", "")
		require.NoError(t, err)
		assert.Nil(t, tlsCfg)
	})

	t.Run("require sets InsecureSkipVerify", func(t *testing.T) {
		tlsCfg, err := buildClickHouseTLS("ch.internal", "require", "", "", "")
		require.NoError(t, err)
		require.NotNil(t, tlsCfg)
		assert.True(t, tlsCfg.InsecureSkipVerify)
	})

	t.Run("verify-ca sets VerifyConnection", func(t *testing.T) {
		tlsCfg, err := buildClickHouseTLS("ch.internal", "verify-ca", caPath, "", "")
		require.NoError(t, err)
		require.NotNil(t, tlsCfg)
		assert.True(t, tlsCfg.InsecureSkipVerify)
		assert.NotNil(t, tlsCfg.VerifyConnection)
	})

	t.Run("verify-full with client certs", func(t *testing.T) {
		tlsCfg, err := buildClickHouseTLS("ch.internal", "verify-full", caPath, certPath, keyPath)
		require.NoError(t, err)
		require.NotNil(t, tlsCfg)
		assert.False(t, tlsCfg.InsecureSkipVerify)
		assert.Equal(t, "ch.internal", tlsCfg.ServerName)
		assert.NotNil(t, tlsCfg.RootCAs)
		assert.Len(t, tlsCfg.Certificates, 1)
	})

	t.Run("partial client cert fails", func(t *testing.T) {
		_, err := buildClickHouseTLS("ch.internal", "verify-full", "", certPath, "")
		assert.Error(t, err)
	})
}

func TestClickHouseSQLSplitAndPrepare(t *testing.T) {
	t.Run("splits respecting quotes and comments", func(t *testing.T) {
		sqlScript := `
-- comment with ; semicolon
SELECT 'a;b' AS s; /* block ; comment */
SELECT "c;d";
`
		stmts := splitClickHouseStatements(sqlScript)
		require.Len(t, stmts, 2)
		assert.Contains(t, stmts[0], "'a;b'")
		assert.Contains(t, stmts[1], `"c;d"`)
	})

	t.Run("rewrites CTAS with primary key into MergeTree ORDER BY", func(t *testing.T) {
		script := `
create table staging.orders
as (select 1 as id, 'a' as name);
create unique index orders_pkey on staging.orders (id);
create index orders_name_idx on staging.orders (name);
`
		stmts := prepareClickHouseStatements(script, "MergeTree()")
		require.Len(t, stmts, 1)
		assert.Equal(t, "CREATE TABLE staging.orders ENGINE = MergeTree() ORDER BY (id) AS select 1 as id, 'a' as name", stmts[0])
	})

	t.Run("rewrites CTAS without primary key to ORDER BY tuple()", func(t *testing.T) {
		script := `create table staging.events as (select 1 as id);`
		stmts := prepareClickHouseStatements(script, "MergeTree()")
		require.Len(t, stmts, 1)
		assert.Equal(t, "CREATE TABLE staging.events ENGINE = MergeTree() ORDER BY tuple() AS select 1 as id", stmts[0])
	})

	t.Run("drops redundant DELETE WHERE true before TRUNCATE TABLE", func(t *testing.T) {
		script := `
delete from staging.orders where true;
truncate table staging.orders;
`
		stmts := prepareClickHouseStatements(script, "MergeTree()")
		require.Len(t, stmts, 1)
		assert.Equal(t, "truncate table staging.orders", stmts[0])
	})

	t.Run("unwraps outer parens around SELECT/WITH in INSERT INTO", func(t *testing.T) {
		script := `insert into staging.orders (id, name) (with s as (select 1 as id, 'x' as name) select * from s)`
		stmts := prepareClickHouseStatements(script, "MergeTree()")
		require.Len(t, stmts, 1)
		assert.Equal(t, "insert into staging.orders (id, name) with s as (select 1 as id, 'x' as name) select * from s", stmts[0])
	})

	t.Run("preserves UNION inside outer parens", func(t *testing.T) {
		script := `insert into staging.orders (id) ((select 1 as id) union all (select 2 as id))`
		stmts := prepareClickHouseStatements(script, "MergeTree()")
		require.Len(t, stmts, 1)
		assert.Equal(t, "insert into staging.orders (id) ((select 1 as id) union all (select 2 as id))", stmts[0])
	})
}

func TestClickHouseColumnSeriesTypeAndConversions(t *testing.T) {
	assert.Equal(t, series.Int, clickHouseColumnSeriesType("Int32"))
	assert.Equal(t, series.Int, clickHouseColumnSeriesType("Nullable(Int64)"))
	assert.Equal(t, series.Int, clickHouseColumnSeriesType("UInt64"))
	assert.Equal(t, series.Int, clickHouseColumnSeriesType("LowCardinality(UInt8)"))
	assert.Equal(t, series.Float, clickHouseColumnSeriesType("Float64"))
	assert.Equal(t, series.Float, clickHouseColumnSeriesType("Nullable(Decimal(10, 2))"))
	assert.Equal(t, series.Bool, clickHouseColumnSeriesType("Bool"))
	assert.Equal(t, series.Bool, clickHouseColumnSeriesType("Nullable(Bool)"))
	assert.Equal(t, series.String, clickHouseColumnSeriesType("String"))
	assert.Equal(t, series.String, clickHouseColumnSeriesType("LowCardinality(Nullable(String))"))
	assert.Equal(t, series.String, clickHouseColumnSeriesType("DateTime64(3)"))
	assert.Equal(t, series.String, clickHouseColumnSeriesType("UUID"))

	d := decimal.RequireFromString("123.45")
	assert.InDelta(t, 123.45, clickHouseAnyToFloat(d), 1e-9)
	assert.InDelta(t, 123.45, clickHouseAnyToFloat(&d), 1e-9)
	assert.InDelta(t, 99.50, clickHouseAnyToFloat("99.50"), 1e-9)
	assert.InDelta(t, 12.34, clickHouseAnyToFloat([]byte("12.34")), 1e-9)

	u := uint64(42)
	assert.Equal(t, 42, clickHouseAnyToInt(&u))
	assert.Equal(t, 77, clickHouseAnyToInt("77"))
	assert.Equal(t, 0, clickHouseAnyToInt(nil))

	b := true
	assert.True(t, clickHouseAnyToBool(&b))
	assert.True(t, clickHouseAnyToBool("true"))
	assert.Equal(t, "hello", clickHouseAnyToString([]byte("hello")))
}

func TestClickHouseDuplicateDatabaseError(t *testing.T) {
	assert.True(t, isClickHouseDuplicateDatabaseError(&proto.Exception{Code: 82, Message: "Database already exists"}))
	assert.False(t, isClickHouseDuplicateDatabaseError(&proto.Exception{Code: 60, Message: "Table doesn't exist"}))
	assert.False(t, isClickHouseDuplicateDatabaseError(errors.New("other")))
}

func TestClickHouseTracer_SkipsOrphanSpansWithoutParent(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	db := sql.OpenDB(newClickHouseTracerConnector(&fakeMySQLConnector{conn: &fakeMySQLConn{}}, "analytics_ch"))
	defer db.Close()

	_, err := db.ExecContext(context.Background(), "SELECT 1")
	require.NoError(t, err)

	assert.Empty(t, exporter.GetSpans(), "background calls without an active parent span must not create orphan spans")
}

func TestClickHouseTracer_EmitsChildSpanWithParent(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	fakeConn := &fakeMySQLConn{}
	db := sql.OpenDB(newClickHouseTracerConnector(&fakeMySQLConnector{conn: fakeConn}, "analytics_ch"))
	defer db.Close()

	parentCtx, parentSpan := otel.Tracer("test").Start(context.Background(), "parent")

	fakeConn.queryErr = sql.ErrNoRows
	_, _ = db.QueryContext(parentCtx, "SELECT * FROM events WHERE id = ?", 7)

	fakeConn.execErr = errors.New("access denied")
	_, _ = db.ExecContext(parentCtx, "INSERT INTO broken VALUES (1)")

	parentSpan.End()

	spans := exporter.GetSpans()
	require.Len(t, spans, 3, "expected 2 clickhouse.query spans + 1 parent span")

	s1 := spans[0]
	assert.Equal(t, "clickhouse.query", s1.Name)
	assert.Equal(t, parentSpan.SpanContext().SpanID(), s1.Parent.SpanID())
	assert.Equal(t, codes.Unset, s1.Status.Code)

	s2 := spans[1]
	assert.Equal(t, "clickhouse.query", s2.Name)
	assert.Equal(t, parentSpan.SpanContext().SpanID(), s2.Parent.SpanID())
	assert.Equal(t, codes.Error, s2.Status.Code)
	assert.NotEmpty(t, s2.Events)
}
