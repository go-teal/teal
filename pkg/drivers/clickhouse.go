package drivers

import (
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/proto"
	"github.com/go-teal/teal/pkg/configs"
	"github.com/rs/zerolog/log"
)

const defaultClickHouseTableEngine = "MergeTree()"

type ClickHouseDBEngine struct {
	dbConnection *configs.DBConnectionConfig
	db           *sql.DB
	tableEngine  string
	schemaMutex  sync.Mutex
}

type ClickHouseDBEngineFactory struct{}

// CreateConnection implements DBconnectionFactory.
func (d *ClickHouseDBEngineFactory) CreateConnection(connection configs.DBConnectionConfig) (DBDriver, error) {
	return initClickHouseDb(&connection)
}

func InitClickHouseDBEngineFactory() DBconnectionFactory {
	return &ClickHouseDBEngineFactory{}
}

func initClickHouseDb(dbConnectionConfig *configs.DBConnectionConfig) (DBDriver, error) {
	chConnection := &ClickHouseDBEngine{
		dbConnection: dbConnectionConfig,
		tableEngine:  defaultClickHouseTableEngine,
	}

	log.Debug().Msgf("Init ClickHouse %s at %s\n", dbConnectionConfig.Name, dbConnectionConfig.Config.Host)

	return chConnection, nil
}

// buildClickHouseOptions builds clickhouse.Options from DBConnectionConfig.
func (d *ClickHouseDBEngine) buildClickHouseOptions() (*clickhouse.Options, string, error) {
	c := d.dbConnection.Config

	host := c.Host
	if host == "" {
		host = "127.0.0.1"
	}

	protocol := clickhouse.Native
	tableEngine := defaultClickHouseTableEngine
	settings := clickhouse.Settings{}
	var compression *clickhouse.Compression
	var dialTimeout time.Duration
	var readTimeout time.Duration

	for _, p := range c.ExtraParams {
		if p == nil || p.Name == "" {
			continue
		}
		key := strings.TrimSpace(p.Name)
		val := strings.TrimSpace(p.Value)
		switch strings.ToLower(key) {
		case "protocol":
			switch strings.ToLower(val) {
			case "", "native":
				protocol = clickhouse.Native
			case "http", "https":
				protocol = clickhouse.HTTP
			default:
				return nil, "", fmt.Errorf("unsupported clickhouse protocol %q (use native or http)", val)
			}
		case "compression":
			switch strings.ToLower(val) {
			case "none", "false", "":
				compression = &clickhouse.Compression{Method: clickhouse.CompressionNone}
			case "lz4":
				compression = &clickhouse.Compression{Method: clickhouse.CompressionLZ4}
			case "zstd":
				compression = &clickhouse.Compression{Method: clickhouse.CompressionZSTD}
			case "gzip":
				compression = &clickhouse.Compression{Method: clickhouse.CompressionGZIP}
			case "br", "brotli":
				compression = &clickhouse.Compression{Method: clickhouse.CompressionBrotli}
			default:
				return nil, "", fmt.Errorf("unsupported clickhouse compression %q", val)
			}
		case "dial_timeout":
			parsed, err := time.ParseDuration(val)
			if err != nil {
				return nil, "", fmt.Errorf("parse clickhouse dial_timeout %q: %w", val, err)
			}
			dialTimeout = parsed
		case "read_timeout":
			parsed, err := time.ParseDuration(val)
			if err != nil {
				return nil, "", fmt.Errorf("parse clickhouse read_timeout %q: %w", val, err)
			}
			readTimeout = parsed
		case "table_engine":
			if val != "" {
				tableEngine = val
			}
		default:
			settings[key] = parseClickHouseSettingValue(val)
		}
	}

	port := c.Port
	if port == 0 {
		if protocol == clickhouse.HTTP {
			port = 8123
		} else {
			port = 9000
		}
	}

	user := c.User
	if user == "" {
		user = "default"
	}
	database := c.Database
	if database == "" {
		database = "default"
	}

	tlsCfg, err := buildClickHouseTLS(host, c.DBSSLMode, c.DBRootCert, c.DBCert, c.DBKey)
	if err != nil {
		return nil, "", err
	}

	opts := &clickhouse.Options{
		Protocol: protocol,
		Addr:     []string{net.JoinHostPort(host, strconv.Itoa(port))},
		Auth: clickhouse.Auth{
			Database: database,
			Username: user,
			Password: c.Password,
		},
		TLS:         tlsCfg,
		Settings:    settings,
		Compression: compression,
		DialTimeout: dialTimeout,
		ReadTimeout: readTimeout,
	}

	if c.PoolMaxConns > 0 {
		opts.MaxOpenConns = c.PoolMaxConns
	}

	return opts, tableEngine, nil
}

func parseClickHouseSettingValue(val string) any {
	if i, err := strconv.ParseInt(val, 10, 64); err == nil {
		return i
	}
	if strings.EqualFold(val, "true") {
		return true
	}
	if strings.EqualFold(val, "false") {
		return false
	}
	return val
}

func buildClickHouseTLS(host, sslMode, rootCert, certFile, keyFile string) (*tls.Config, error) {
	mode := strings.ToLower(strings.TrimSpace(sslMode))
	hasCustomCerts := rootCert != "" || certFile != "" || keyFile != ""

	if mode == "disable" || mode == "false" {
		return nil, nil
	}
	if mode == "" && !hasCustomCerts {
		return nil, nil
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
	}

	if rootCert != "" {
		pemBytes, err := os.ReadFile(rootCert)
		if err != nil {
			return nil, fmt.Errorf("read clickhouse root cert %q: %w", rootCert, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("parse clickhouse root cert %q: invalid PEM", rootCert)
		}
		tlsCfg.RootCAs = pool
	}

	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return nil, fmt.Errorf("both db_cert and db_key must be provided for ClickHouse client certificate auth")
		}
		clientCert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, fmt.Errorf("load clickhouse client keypair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{clientCert}
	}

	switch mode {
	case "require", "skip-verify":
		tlsCfg.InsecureSkipVerify = true
	case "verify-ca":
		tlsCfg.InsecureSkipVerify = true
		tlsCfg.VerifyConnection = func(cs tls.ConnectionState) error {
			opts := x509.VerifyOptions{
				Roots:         tlsCfg.RootCAs,
				Intermediates: x509.NewCertPool(),
			}
			for _, cert := range cs.PeerCertificates[1:] {
				opts.Intermediates.AddCert(cert)
			}
			_, err := cs.PeerCertificates[0].Verify(opts)
			return err
		}
	case "", "verify-full", "true":
		// Standard TLS verification with ServerName + RootCAs.
	default:
		return nil, fmt.Errorf("unsupported clickhouse ssl mode %q", sslMode)
	}

	return tlsCfg, nil
}

// Connect implements DBDriver.
func (d *ClickHouseDBEngine) Connect() error {
	opts, tableEngine, err := d.buildClickHouseOptions()
	if err != nil {
		return err
	}
	d.tableEngine = tableEngine

	connector := clickhouse.Connector(opts)
	d.db = sql.OpenDB(newClickHouseTracerConnector(connector, opts.Auth.Database))
	if d.dbConnection.Config.PoolMaxConns > 0 {
		d.db.SetMaxOpenConns(d.dbConnection.Config.PoolMaxConns)
	}

	if err := d.db.Ping(); err != nil {
		_ = d.db.Close()
		d.db = nil
		return err
	}

	log.Debug().
		Str("host", d.dbConnection.Config.Host).
		Int("port", d.dbConnection.Config.Port).
		Msg("Connected to ClickHouse")
	return nil
}

// Close implements DBDriver.
func (d *ClickHouseDBEngine) Close() error {
	log.Debug().
		Str("host", d.dbConnection.Config.Host).
		Int("port", d.dbConnection.Config.Port).
		Msg("disconnected")
	if d.db == nil {
		return nil
	}
	return d.db.Close()
}

// Begin implements DBDriver.
func (d *ClickHouseDBEngine) Begin() (interface{}, error) {
	return d.db.Begin()
}

// Commit implements DBDriver.
func (d *ClickHouseDBEngine) Commit(tx interface{}) error {
	return tx.(*sql.Tx).Commit()
}

// Rollback implements DBDriver.
func (d *ClickHouseDBEngine) Rollback(tx interface{}) error {
	return tx.(*sql.Tx).Rollback()
}

// Exec implements DBDriver.
//
// ClickHouse executes one statement per protocol message, requires an ENGINE /
// ORDER BY clause on CTAS, and rejects parenthesized SELECT bodies on INSERT.
// prepareClickHouseStatements splits multi-statement DDL and adapts generated
// ANSI DDL transparently.
func (d *ClickHouseDBEngine) Exec(tx interface{}, sqlQuery string) error {
	engine := d.tableEngine
	if engine == "" {
		engine = defaultClickHouseTableEngine
	}
	statements := prepareClickHouseStatements(sqlQuery, engine)
	sqlTx := tx.(*sql.Tx)

	for _, stmt := range statements {
		log.Debug().Str("sql", stmt).Msg("Executing ClickHouse SQL query")
		if _, err := sqlTx.Exec(stmt); err != nil {
			log.Error().Caller().Str("sql", stmt).Err(err).Msg("ClickHouse SQL execution failed")
			return err
		}
	}
	return nil
}

func (d *ClickHouseDBEngine) splitTableName(tableName string) (schema string, table string) {
	if schema, table, ok := strings.Cut(tableName, "."); ok {
		return schema, table
	}
	db := d.dbConnection.Config.Database
	if db == "" {
		db = "default"
	}
	return db, tableName
}

func quoteClickHouseIdentifier(ident string) string {
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

// CheckSchemaExists implements DBDriver.
func (d *ClickHouseDBEngine) CheckSchemaExists(tx interface{}, tableName string) bool {
	splitted := strings.Split(tableName, ".")
	query := "SELECT count(DISTINCT schema_name) FROM information_schema.schemata WHERE schema_name = ?"
	var count uint64
	err := tx.(*sql.Tx).QueryRow(query, splitted[0]).Scan(&count)
	if err != nil {
		panic(err)
	}
	return count > 0
}

// CreateSchema implements DBDriver.
//
// In ClickHouse, DATABASE is equivalent to SCHEMA. Concurrent asset goroutines
// in this process are serialized via schemaMutex, and DATABASE_ALREADY_EXISTS
// (code 82) is treated as idempotent success.
func (d *ClickHouseDBEngine) CreateSchema(tx interface{}, schemaName string) error {
	d.schemaMutex.Lock()
	defer d.schemaMutex.Unlock()

	sqlTx := tx.(*sql.Tx)
	_, err := sqlTx.Exec(fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", quoteClickHouseIdentifier(schemaName)))
	if err != nil {
		if isClickHouseDuplicateDatabaseError(err) {
			log.Debug().Str("schema", schemaName).Msg("Database has been created by a concurrent session")
			return nil
		}
		log.Error().Caller().Str("schema", schemaName).Err(err).Msg("Failed to create database")
		return err
	}
	return nil
}

func isClickHouseDuplicateDatabaseError(err error) bool {
	var chErr *proto.Exception
	if !errors.As(err, &chErr) {
		return false
	}
	// 82 - DATABASE_ALREADY_EXISTS
	return chErr.Code == 82
}

// CheckTableExists implements DBDriver.
func (d *ClickHouseDBEngine) CheckTableExists(tx interface{}, tableName string) bool {
	schema, table := d.splitTableName(tableName)
	query := "SELECT count(DISTINCT table_name) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?"
	var count uint64
	err := tx.(*sql.Tx).QueryRow(query, schema, table).Scan(&count)
	if err != nil {
		panic(err)
	}
	return count > 0
}

// GetListOfFields implements DBDriver.
func (d *ClickHouseDBEngine) GetListOfFields(tx interface{}, tableName string) []string {
	var fields []string
	schema, table := d.splitTableName(tableName)
	rows, err := tx.(*sql.Tx).Query(
		"SELECT column_name FROM information_schema.columns WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position",
		schema,
		table,
	)
	if err != nil {
		panic(err)
	}
	defer rows.Close()

	for rows.Next() {
		var field string
		if err := rows.Scan(&field); err != nil {
			panic(err)
		}
		fields = append(fields, field)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return fields
}

// GetRawConnection implements DBDriver.
func (d *ClickHouseDBEngine) GetRawConnection() interface{} {
	return d.db
}

// database/sql.DB is safe for concurrent use; each Begin/Query checks out its
// own connection from the pool. No driver-level serialization needed.
func (d *ClickHouseDBEngine) ConcurrencyLock()   {}
func (d *ClickHouseDBEngine) ConcurrencyUnlock() {}
