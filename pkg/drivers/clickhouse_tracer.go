package drivers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"

	"github.com/go-teal/teal/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// clickHouseTracerConnector wraps a clickhouse-go/v2 database/sql/driver.Connector
// so that context-aware queries emit OpenTelemetry child spans (`clickhouse.query`)
// when the incoming context already carries an active span. Background driver calls
// without an active parent span remain untraced, mirroring pgxTracer and mysqlTracerConnector.
type clickHouseTracerConnector struct {
	base   driver.Connector
	dbName string
}

func newClickHouseTracerConnector(base driver.Connector, dbName string) driver.Connector {
	return &clickHouseTracerConnector{
		base:   base,
		dbName: dbName,
	}
}

func (c *clickHouseTracerConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &clickHouseTracerConn{
		conn:   conn,
		dbName: c.dbName,
	}, nil
}

func (c *clickHouseTracerConnector) Driver() driver.Driver {
	return c.base.Driver()
}

type clickHouseTracerConn struct {
	conn   driver.Conn
	dbName string
}

func startClickHouseQuerySpan(ctx context.Context, dbName, query string) (context.Context, func(error)) {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, func(error) {}
	}
	attrs := []attribute.KeyValue{
		attribute.String("db.system.name", "clickhouse"),
		attribute.String("db.system", "clickhouse"),
		attribute.String("db.query.text", tracing.TruncateSQL(query, tracing.DefaultMaxSQLBytes)),
	}
	if dbName != "" {
		attrs = append(attrs, attribute.String("db.namespace", dbName))
	}
	ctx, span := tracing.Tracer().Start(
		ctx,
		"clickhouse.query",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
	return ctx, func(err error) {
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, driver.ErrSkip) {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}
}

func (c *clickHouseTracerConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &clickHouseTracerStmt{stmt: stmt, query: query, dbName: c.dbName}, nil
}

func (c *clickHouseTracerConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	var (
		stmt driver.Stmt
		err  error
	)
	if pc, ok := c.conn.(driver.ConnPrepareContext); ok {
		stmt, err = pc.PrepareContext(ctx, query)
	} else {
		stmt, err = c.conn.Prepare(query)
	}
	if err != nil {
		return nil, err
	}
	return &clickHouseTracerStmt{stmt: stmt, query: query, dbName: c.dbName}, nil
}

func (c *clickHouseTracerConn) Close() error {
	return c.conn.Close()
}

//nolint:staticcheck // driver.Conn requires Begin for interface satisfaction.
func (c *clickHouseTracerConn) Begin() (driver.Tx, error) {
	return c.conn.Begin()
}

func (c *clickHouseTracerConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.conn.Begin()
}

func (c *clickHouseTracerConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ec, ok := c.conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	ctx, end := startClickHouseQuerySpan(ctx, c.dbName, query)
	res, err := ec.ExecContext(ctx, query, args)
	end(err)
	return res, err
}

func (c *clickHouseTracerConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	ctx, end := startClickHouseQuerySpan(ctx, c.dbName, query)
	rows, err := qc.QueryContext(ctx, query, args)
	end(err)
	return rows, err
}

func (c *clickHouseTracerConn) Ping(ctx context.Context) error {
	if p, ok := c.conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *clickHouseTracerConn) ResetSession(ctx context.Context) error {
	if sr, ok := c.conn.(driver.SessionResetter); ok {
		return sr.ResetSession(ctx)
	}
	return nil
}

func (c *clickHouseTracerConn) IsValid() bool {
	if v, ok := c.conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

// CheckNamedValue forwards clickhouse-go's extended parameter type support
// (uint64, int32, decimal.Decimal, uuid.UUID, etc.) through the tracer wrapper.
func (c *clickHouseTracerConn) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := c.conn.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

type clickHouseTracerStmt struct {
	stmt   driver.Stmt
	query  string
	dbName string
}

func (s *clickHouseTracerStmt) Close() error {
	return s.stmt.Close()
}

func (s *clickHouseTracerStmt) NumInput() int {
	return s.stmt.NumInput()
}

//nolint:staticcheck // driver.Stmt requires Exec for interface satisfaction.
func (s *clickHouseTracerStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.stmt.Exec(args)
}

//nolint:staticcheck // driver.Stmt requires Query for interface satisfaction.
func (s *clickHouseTracerStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.stmt.Query(args)
}

func (s *clickHouseTracerStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	ctx, end := startClickHouseQuerySpan(ctx, s.dbName, s.query)
	var (
		res driver.Result
		err error
	)
	if sec, ok := s.stmt.(driver.StmtExecContext); ok {
		res, err = sec.ExecContext(ctx, args)
	} else {
		vals, convErr := namedValuesToValues(args)
		if convErr != nil {
			end(convErr)
			return nil, convErr
		}
		res, err = s.stmt.Exec(vals)
	}
	end(err)
	return res, err
}

func (s *clickHouseTracerStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	ctx, end := startClickHouseQuerySpan(ctx, s.dbName, s.query)
	var (
		rows driver.Rows
		err  error
	)
	if sqc, ok := s.stmt.(driver.StmtQueryContext); ok {
		rows, err = sqc.QueryContext(ctx, args)
	} else {
		vals, convErr := namedValuesToValues(args)
		if convErr != nil {
			end(convErr)
			return nil, convErr
		}
		rows, err = s.stmt.Query(vals)
	}
	end(err)
	return rows, err
}

func (s *clickHouseTracerStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := s.stmt.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}
