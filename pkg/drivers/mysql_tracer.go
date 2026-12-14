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

// mysqlTracerConnector wraps a database/sql/driver.Connector so that
// context-aware queries emit OpenTelemetry child spans (`mysql.query`) when
// the incoming context already carries an active span. Background driver calls
// without an active parent span remain untraced, mirroring pgxTracer.
type mysqlTracerConnector struct {
	base              driver.Connector
	dbName            string
	interpolateParams bool
}

func newMySQLTracerConnector(base driver.Connector, dbName string, interpolateParams bool) driver.Connector {
	return &mysqlTracerConnector{
		base:              base,
		dbName:            dbName,
		interpolateParams: interpolateParams,
	}
}

func (c *mysqlTracerConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &mysqlTracerConn{
		conn:              conn,
		dbName:            c.dbName,
		interpolateParams: c.interpolateParams,
	}, nil
}

func (c *mysqlTracerConnector) Driver() driver.Driver {
	return c.base.Driver()
}

type mysqlTracerConn struct {
	conn              driver.Conn
	dbName            string
	interpolateParams bool
}

func startMySQLQuerySpan(ctx context.Context, dbName, query string) (context.Context, func(error)) {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx, func(error) {}
	}
	attrs := []attribute.KeyValue{
		attribute.String("db.system.name", "mysql"),
		attribute.String("db.system", "mysql"),
		attribute.String("db.query.text", tracing.TruncateSQL(query, tracing.DefaultMaxSQLBytes)),
	}
	if dbName != "" {
		attrs = append(attrs, attribute.String("db.namespace", dbName))
	}
	ctx, span := tracing.Tracer().Start(
		ctx,
		"mysql.query",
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

func (c *mysqlTracerConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	return &mysqlTracerStmt{stmt: stmt, query: query, dbName: c.dbName}, nil
}

func (c *mysqlTracerConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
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
	return &mysqlTracerStmt{stmt: stmt, query: query, dbName: c.dbName}, nil
}

func (c *mysqlTracerConn) Close() error {
	return c.conn.Close()
}

//nolint:staticcheck // driver.Conn requires Begin for interface satisfaction.
func (c *mysqlTracerConn) Begin() (driver.Tx, error) {
	return c.conn.Begin()
}

func (c *mysqlTracerConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.conn.Begin()
}

func (c *mysqlTracerConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ec, ok := c.conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	// When InterpolateParams is disabled, go-sql-driver/mysql returns ErrSkip
	// for parameterized queries so database/sql falls back to PrepareContext.
	// Returning ErrSkip before starting a span avoids emitting an extra span.
	if !c.interpolateParams && len(args) > 0 {
		return nil, driver.ErrSkip
	}
	ctx, end := startMySQLQuerySpan(ctx, c.dbName, query)
	res, err := ec.ExecContext(ctx, query, args)
	end(err)
	return res, err
}

func (c *mysqlTracerConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if !c.interpolateParams && len(args) > 0 {
		return nil, driver.ErrSkip
	}
	ctx, end := startMySQLQuerySpan(ctx, c.dbName, query)
	rows, err := qc.QueryContext(ctx, query, args)
	end(err)
	return rows, err
}

func (c *mysqlTracerConn) Ping(ctx context.Context) error {
	if p, ok := c.conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *mysqlTracerConn) ResetSession(ctx context.Context) error {
	if sr, ok := c.conn.(driver.SessionResetter); ok {
		return sr.ResetSession(ctx)
	}
	return nil
}

func (c *mysqlTracerConn) IsValid() bool {
	if v, ok := c.conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type mysqlTracerStmt struct {
	stmt   driver.Stmt
	query  string
	dbName string
}

func (s *mysqlTracerStmt) Close() error {
	return s.stmt.Close()
}

func (s *mysqlTracerStmt) NumInput() int {
	return s.stmt.NumInput()
}

//nolint:staticcheck // driver.Stmt requires Exec for interface satisfaction.
func (s *mysqlTracerStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.stmt.Exec(args)
}

//nolint:staticcheck // driver.Stmt requires Query for interface satisfaction.
func (s *mysqlTracerStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.stmt.Query(args)
}

func (s *mysqlTracerStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	ctx, end := startMySQLQuerySpan(ctx, s.dbName, s.query)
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

func (s *mysqlTracerStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	ctx, end := startMySQLQuerySpan(ctx, s.dbName, s.query)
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

func namedValuesToValues(args []driver.NamedValue) ([]driver.Value, error) {
	vals := make([]driver.Value, len(args))
	for i, arg := range args {
		vals[i] = arg.Value
	}
	return vals, nil
}
