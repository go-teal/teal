package drivers

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"database/sql/driver"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/go-teal/gota/series"
	"github.com/go-teal/teal/pkg/configs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"gopkg.in/yaml.v2"
)

func unmarshalDBConfig(t *testing.T, raw string) configs.DBConnectionConfig {
	t.Helper()
	var cfg configs.DBConnectionConfig
	require.NoError(t, yaml.Unmarshal([]byte(raw), &cfg))
	return cfg
}

func TestMySQLFactoryRegistration(t *testing.T) {
	cfg := unmarshalDBConfig(t, `
name: analytics_mysql
type: mysql
config:
  host: 127.0.0.1
  port: 3306
  database: analytics
  user: teal
  password: secret
`)

	drv, err := EstablishDBConnection(&cfg)
	require.NoError(t, err)
	require.IsType(t, &MySQLDBEngine{}, drv)
}

func TestMySQLBuildConfigDefaultsAndParams(t *testing.T) {
	cfg := unmarshalDBConfig(t, `
name: test
type: mysql
config:
  database: analytics
  user: teal
  password: secret
  db_sslnmode: disable
  extraParams:
    - name: charset
      value: utf8mb4
    - name: timeout
      value: 5s
`)

	engine := &MySQLDBEngine{dbConnection: &cfg}
	mysqlCfg, err := engine.buildMySQLConfig()
	require.NoError(t, err)

	assert.Equal(t, "127.0.0.1:3306", mysqlCfg.Addr)
	assert.Equal(t, "tcp", mysqlCfg.Net)
	assert.Equal(t, "teal", mysqlCfg.User)
	assert.Equal(t, "secret", mysqlCfg.Passwd)
	assert.Equal(t, "analytics", mysqlCfg.DBName)
	assert.True(t, mysqlCfg.MultiStatements)
	assert.Equal(t, "false", mysqlCfg.TLSConfig)
	assert.Nil(t, mysqlCfg.TLS)
	assert.Equal(t, "utf8mb4", mysqlCfg.Params["charset"])
	assert.Equal(t, "5s", mysqlCfg.Params["timeout"])
}

func TestMySQLSSLModeMapping(t *testing.T) {
	cases := []struct {
		mode     string
		expected string
	}{
		{"", ""},
		{"disable", "false"},
		{"false", "false"},
		{"allow", "preferred"},
		{"prefer", "preferred"},
		{"preferred", "preferred"},
		{"require", "skip-verify"},
		{"skip-verify", "skip-verify"},
		{"verify-ca", "true"},
		{"verify-full", "true"},
		{"true", "true"},
		{"custom-tls", "custom-tls"},
	}

	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			cfg := mysql.NewConfig()
			err := configureMySQLTLS(cfg, "db.internal", tc.mode, "", "", "")
			require.NoError(t, err)
			assert.Equal(t, tc.expected, cfg.TLSConfig)
			assert.Nil(t, cfg.TLS)
		})
	}
}

func TestMySQLTLSWithCustomCerts(t *testing.T) {
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "db.internal"},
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

	t.Run("verify-full with root and client cert", func(t *testing.T) {
		cfg := mysql.NewConfig()
		require.NoError(t, configureMySQLTLS(cfg, "db.internal", "verify-full", caPath, certPath, keyPath))
		require.NotNil(t, cfg.TLS)
		assert.False(t, cfg.TLS.InsecureSkipVerify)
		assert.Equal(t, "db.internal", cfg.TLS.ServerName)
		assert.NotNil(t, cfg.TLS.RootCAs)
		assert.Len(t, cfg.TLS.Certificates, 1)
	})

	t.Run("verify-ca sets custom verifier", func(t *testing.T) {
		cfg := mysql.NewConfig()
		require.NoError(t, configureMySQLTLS(cfg, "db.internal", "verify-ca", caPath, "", ""))
		require.NotNil(t, cfg.TLS)
		assert.True(t, cfg.TLS.InsecureSkipVerify)
		assert.NotNil(t, cfg.TLS.VerifyConnection)
	})

	t.Run("require with root cert skips verification", func(t *testing.T) {
		cfg := mysql.NewConfig()
		require.NoError(t, configureMySQLTLS(cfg, "db.internal", "require", caPath, "", ""))
		require.NotNil(t, cfg.TLS)
		assert.True(t, cfg.TLS.InsecureSkipVerify)
	})

	t.Run("missing client key fails", func(t *testing.T) {
		cfg := mysql.NewConfig()
		err := configureMySQLTLS(cfg, "db.internal", "verify-full", "", certPath, "")
		assert.Error(t, err)
	})

	t.Run("missing root cert file fails", func(t *testing.T) {
		cfg := mysql.NewConfig()
		err := configureMySQLTLS(cfg, "db.internal", "verify-full", filepath.Join(dir, "nope.pem"), "", "")
		assert.Error(t, err)
	})
}

func TestMySQLSchemaLockName(t *testing.T) {
	longSchema := strings.Repeat("stage_", 20)
	lockName := mysqlSchemaLockName(longSchema)
	assert.LessOrEqual(t, len(lockName), 64)
	assert.Equal(t, lockName, mysqlSchemaLockName(longSchema))
	assert.NotEqual(t, lockName, mysqlSchemaLockName("other_stage"))
}

func TestMySQLDuplicateSchemaError(t *testing.T) {
	assert.True(t, isMySQLDuplicateSchemaError(&mysql.MySQLError{Number: 1007, Message: "database exists"}))
	assert.False(t, isMySQLDuplicateSchemaError(&mysql.MySQLError{Number: 1044, Message: "access denied"}))
	assert.False(t, isMySQLDuplicateSchemaError(errors.New("some other error")))
}

func TestMySQLSplitTableName(t *testing.T) {
	cfg := unmarshalDBConfig(t, `
name: test
type: mysql
config:
  database: default_db
`)
	engine := &MySQLDBEngine{dbConnection: &cfg}

	schema, table := engine.splitTableName("staging.orders")
	assert.Equal(t, "staging", schema)
	assert.Equal(t, "orders", table)

	schema, table = engine.splitTableName("orders")
	assert.Equal(t, "default_db", schema)
	assert.Equal(t, "orders", table)
}

func TestMySQLColumnSeriesType(t *testing.T) {
	assert.Equal(t, series.Int, mysqlColumnSeriesType("INT"))
	assert.Equal(t, series.Int, mysqlColumnSeriesType("BIGINT"))
	assert.Equal(t, series.Int, mysqlColumnSeriesType("TINYINT"))
	assert.Equal(t, series.Int, mysqlColumnSeriesType("UNSIGNED INT"))
	assert.Equal(t, series.Int, mysqlColumnSeriesType("UNSIGNED BIGINT"))
	assert.Equal(t, series.Float, mysqlColumnSeriesType("DOUBLE"))
	assert.Equal(t, series.Float, mysqlColumnSeriesType("FLOAT"))
	assert.Equal(t, series.Float, mysqlColumnSeriesType("DECIMAL"))
	assert.Equal(t, series.String, mysqlColumnSeriesType("VARCHAR"))
	assert.Equal(t, series.String, mysqlColumnSeriesType("TEXT"))
	assert.Equal(t, series.String, mysqlColumnSeriesType("DATETIME"))
	assert.Equal(t, series.String, mysqlColumnSeriesType("JSON"))
}

func TestMySQLColumnDDLType(t *testing.T) {
	typ, err := mysqlColumnDDLType(series.String)
	require.NoError(t, err)
	assert.Equal(t, "TEXT", typ)

	typ, err = mysqlColumnDDLType(series.Float)
	require.NoError(t, err)
	assert.Equal(t, "DOUBLE", typ)

	typ, err = mysqlColumnDDLType(series.Int)
	require.NoError(t, err)
	assert.Equal(t, "BIGINT", typ)

	typ, err = mysqlColumnDDLType(series.Bool)
	require.NoError(t, err)
	assert.Equal(t, "BOOLEAN", typ)
}

// --- Fake database/sql/driver for testing mysqlTracerConnector ---

type fakeMySQLConnector struct {
	conn *fakeMySQLConn
}

func (f *fakeMySQLConnector) Connect(context.Context) (driver.Conn, error) { return f.conn, nil }
func (f *fakeMySQLConnector) Driver() driver.Driver                        { return nil }

type fakeMySQLConn struct {
	queryErr error
	execErr  error
}

func (c *fakeMySQLConn) Prepare(string) (driver.Stmt, error) {
	return &fakeMySQLStmt{queryErr: c.queryErr, execErr: c.execErr}, nil
}
func (c *fakeMySQLConn) Close() error              { return nil }
func (c *fakeMySQLConn) Begin() (driver.Tx, error) { return nil, nil }
func (c *fakeMySQLConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), c.execErr
}
func (c *fakeMySQLConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, c.queryErr
}

type fakeMySQLStmt struct {
	queryErr error
	execErr  error
}

func (s *fakeMySQLStmt) Close() error  { return nil }
func (s *fakeMySQLStmt) NumInput() int { return -1 }
func (s *fakeMySQLStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), s.execErr
}
func (s *fakeMySQLStmt) Query([]driver.Value) (driver.Rows, error) {
	return nil, s.queryErr
}

func TestMySQLTracer_SkipsOrphanSpansWithoutParent(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	db := sql.OpenDB(newMySQLTracerConnector(&fakeMySQLConnector{conn: &fakeMySQLConn{}}, "analytics_db", false))
	defer db.Close()

	_, err := db.ExecContext(context.Background(), "SELECT 1")
	require.NoError(t, err)

	assert.Empty(t, exporter.GetSpans(), "background calls without an active parent span must not create orphan spans")
}

func TestMySQLTracer_EmitsChildSpanWithParent(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prev)
	})

	fakeConn := &fakeMySQLConn{}
	db := sql.OpenDB(newMySQLTracerConnector(&fakeMySQLConnector{conn: fakeConn}, "analytics_db", false))
	defer db.Close()

	parentCtx, parentSpan := otel.Tracer("test").Start(context.Background(), "parent")

	// 1. Parameterized query with ErrNoRows (goes through PrepareContext -> Stmt.QueryContext):
	// must produce a single span and NOT mark ErrNoRows as an error.
	fakeConn.queryErr = sql.ErrNoRows
	_, _ = db.QueryContext(parentCtx, "SELECT * FROM users WHERE id = ?", 42)

	// 2. Non-parameterized exec with a real error: must mark span as Error.
	fakeConn.execErr = errors.New("access denied")
	_, _ = db.ExecContext(parentCtx, "INSERT INTO broken VALUES (1)")

	parentSpan.End()

	spans := exporter.GetSpans()
	require.Len(t, spans, 3, "expected 2 mysql.query spans + 1 parent span")

	s1 := spans[0]
	assert.Equal(t, "mysql.query", s1.Name)
	assert.Equal(t, parentSpan.SpanContext().SpanID(), s1.Parent.SpanID())
	assert.Equal(t, codes.Unset, s1.Status.Code)

	s2 := spans[1]
	assert.Equal(t, "mysql.query", s2.Name)
	assert.Equal(t, parentSpan.SpanContext().SpanID(), s2.Parent.SpanID())
	assert.Equal(t, codes.Error, s2.Status.Code)
	assert.NotEmpty(t, s2.Events)
}
