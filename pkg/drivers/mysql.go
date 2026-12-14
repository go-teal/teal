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

	"github.com/go-sql-driver/mysql"
	"github.com/go-teal/teal/pkg/configs"
	"github.com/rs/zerolog/log"
)

type MySQLDBEngine struct {
	dbConnection *configs.DBConnectionConfig
	db           *sql.DB
	schemaMutex  sync.Mutex
}

type MySQLDBEngineFactory struct{}

// CreateConnection implements DBconnectionFactory.
func (d *MySQLDBEngineFactory) CreateConnection(connection configs.DBConnectionConfig) (DBDriver, error) {
	return initMySQLDb(&connection)
}

func InitMySQLDBEngineFactory() DBconnectionFactory {
	return &MySQLDBEngineFactory{}
}

func initMySQLDb(dbConnectionConfig *configs.DBConnectionConfig) (DBDriver, error) {
	mysqlConnection := &MySQLDBEngine{
		dbConnection: dbConnectionConfig,
	}

	log.Debug().Msgf("Init MySQL %s at %s\n", dbConnectionConfig.Name, dbConnectionConfig.Config.Host)

	return mysqlConnection, nil
}

// buildMySQLConfig builds a go-sql-driver/mysql Config from DBConnectionConfig.
func (d *MySQLDBEngine) buildMySQLConfig() (*mysql.Config, error) {
	c := d.dbConnection.Config
	cfg := mysql.NewConfig()
	cfg.User = c.User
	cfg.Passwd = c.Password
	cfg.Net = "tcp"

	host := c.Host
	if host == "" {
		host = "127.0.0.1"
	}
	port := c.Port
	if port == 0 {
		port = 3306
	}
	cfg.Addr = net.JoinHostPort(host, strconv.Itoa(port))
	cfg.DBName = c.Database

	// Generated DDL (CREATE TABLE + indexes, DELETE + TRUNCATE) executes
	// multiple SQL statements in a single Exec call.
	cfg.MultiStatements = true

	if len(c.ExtraParams) > 0 {
		cfg.Params = make(map[string]string, len(c.ExtraParams))
		for _, p := range c.ExtraParams {
			if p == nil || p.Name == "" {
				continue
			}
			cfg.Params[p.Name] = p.Value
		}
	}

	if err := configureMySQLTLS(cfg, host, c.DBSSLMode, c.DBRootCert, c.DBCert, c.DBKey); err != nil {
		return nil, err
	}

	return cfg, nil
}

func configureMySQLTLS(cfg *mysql.Config, host, sslMode, rootCert, certFile, keyFile string) error {
	mode := strings.ToLower(strings.TrimSpace(sslMode))
	hasCustomCerts := rootCert != "" || certFile != "" || keyFile != ""

	if !hasCustomCerts {
		switch mode {
		case "":
			return nil
		case "disable", "false":
			cfg.TLSConfig = "false"
		case "allow", "prefer", "preferred":
			cfg.TLSConfig = "preferred"
		case "require", "skip-verify":
			cfg.TLSConfig = "skip-verify"
		case "verify-ca", "verify-full", "true":
			cfg.TLSConfig = "true"
		default:
			cfg.TLSConfig = sslMode
		}
		return nil
	}

	if mode == "disable" || mode == "false" {
		cfg.TLSConfig = "false"
		return nil
	}

	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		ServerName: host,
	}

	if rootCert != "" {
		pemBytes, err := os.ReadFile(rootCert)
		if err != nil {
			return fmt.Errorf("read mysql root cert %q: %w", rootCert, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return fmt.Errorf("parse mysql root cert %q: invalid PEM", rootCert)
		}
		tlsCfg.RootCAs = pool
	}

	if certFile != "" || keyFile != "" {
		if certFile == "" || keyFile == "" {
			return fmt.Errorf("both db_cert and db_key must be provided for MySQL client certificate auth")
		}
		clientCert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return fmt.Errorf("load mysql client keypair: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{clientCert}
	}

	switch mode {
	case "require", "skip-verify":
		tlsCfg.InsecureSkipVerify = true
	case "verify-ca":
		// Verify the certificate chain against RootCAs without enforcing hostname match.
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
	}

	cfg.TLS = tlsCfg
	return nil
}

// Connect implements DBDriver.
func (d *MySQLDBEngine) Connect() error {
	cfg, err := d.buildMySQLConfig()
	if err != nil {
		return err
	}

	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return err
	}

	interpolate := cfg.InterpolateParams || strings.EqualFold(cfg.Params["interpolateParams"], "true")
	d.db = sql.OpenDB(newMySQLTracerConnector(connector, d.dbConnection.Config.Database, interpolate))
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
		Msg("Connected to MySQL")
	return nil
}

// Close implements DBDriver.
func (d *MySQLDBEngine) Close() error {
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
func (d *MySQLDBEngine) Begin() (interface{}, error) {
	return d.db.Begin()
}

// Commit implements DBDriver.
func (d *MySQLDBEngine) Commit(tx interface{}) error {
	return tx.(*sql.Tx).Commit()
}

// Rollback implements DBDriver.
func (d *MySQLDBEngine) Rollback(tx interface{}) error {
	return tx.(*sql.Tx).Rollback()
}

// Exec implements DBDriver.
func (d *MySQLDBEngine) Exec(tx interface{}, sqlQuery string) error {
	log.Debug().Str("sql", sqlQuery).Msg("Executing SQL query")
	_, err := tx.(*sql.Tx).Exec(sqlQuery)
	if err != nil {
		log.Error().Caller().Str("sql", sqlQuery).Err(err).Msg("SQL execution failed")
	}
	return err
}

func (d *MySQLDBEngine) splitTableName(tableName string) (schema string, table string) {
	if schema, table, ok := strings.Cut(tableName, "."); ok {
		return schema, table
	}
	return d.dbConnection.Config.Database, tableName
}

func quoteMySQLIdentifier(ident string) string {
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

// CheckSchemaExists implements DBDriver.
func (d *MySQLDBEngine) CheckSchemaExists(tx interface{}, tableName string) bool {
	splitted := strings.Split(tableName, ".")
	query := "SELECT count(DISTINCT schema_name) FROM information_schema.schemata WHERE schema_name = ?;"
	var count int
	err := tx.(*sql.Tx).QueryRow(query, splitted[0]).Scan(&count)
	if err != nil {
		panic(err)
	}
	return count > 0
}

// CreateSchema implements DBDriver.
//
// In MySQL, SCHEMA is a synonym for DATABASE. Concurrent asset goroutines in
// this process are serialized with schemaMutex, and concurrent teal processes
// targeting the same MySQL server are serialized with a named advisory lock
// via GET_LOCK / RELEASE_LOCK.
func (d *MySQLDBEngine) CreateSchema(tx interface{}, schemaName string) error {
	d.schemaMutex.Lock()
	defer d.schemaMutex.Unlock()

	sqlTx := tx.(*sql.Tx)
	lockName := mysqlSchemaLockName(schemaName)

	var lockAcquired sql.NullInt64
	if err := sqlTx.QueryRow("SELECT GET_LOCK(?, 30);", lockName).Scan(&lockAcquired); err != nil {
		log.Error().Caller().Str("schema", schemaName).Err(err).Msg("Failed to acquire schema lock")
		return err
	}
	if !lockAcquired.Valid || lockAcquired.Int64 != 1 {
		err := fmt.Errorf("timed out acquiring MySQL schema lock for %q", schemaName)
		log.Error().Caller().Str("schema", schemaName).Err(err).Msg("Failed to acquire schema lock")
		return err
	}
	defer func() {
		var released sql.NullInt64
		if err := sqlTx.QueryRow("SELECT RELEASE_LOCK(?);", lockName).Scan(&released); err != nil {
			log.Warn().Str("schema", schemaName).Err(err).Msg("Failed to release schema lock")
		}
	}()

	_, err := sqlTx.Exec(fmt.Sprintf("CREATE SCHEMA IF NOT EXISTS %s;", quoteMySQLIdentifier(schemaName)))
	if err != nil {
		if isMySQLDuplicateSchemaError(err) {
			log.Debug().Str("schema", schemaName).Msg("Schema has been created by a concurrent session")
			return nil
		}
		log.Error().Caller().Str("schema", schemaName).Err(err).Msg("Failed to create schema")
		return err
	}
	return nil
}

// mysqlSchemaLockName maps a schema name to a deterministic <=64-byte advisory
// lock name (MySQL enforces a 64-character limit on GET_LOCK names).
func mysqlSchemaLockName(schemaName string) string {
	return fmt.Sprintf("teal.schema.%016x", uint64(schemaAdvisoryLockID(schemaName)))
}

func isMySQLDuplicateSchemaError(err error) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	// 1007 - ER_DB_CREATE_EXISTS
	return mysqlErr.Number == 1007
}

// CheckTableExists implements DBDriver.
func (d *MySQLDBEngine) CheckTableExists(tx interface{}, tableName string) bool {
	schema, table := d.splitTableName(tableName)
	query := "SELECT count(DISTINCT table_name) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?;"
	var count int
	err := tx.(*sql.Tx).QueryRow(query, schema, table).Scan(&count)
	if err != nil {
		panic(err)
	}
	return count > 0
}

// GetListOfFields implements DBDriver.
func (d *MySQLDBEngine) GetListOfFields(tx interface{}, tableName string) []string {
	var fields []string
	schema, table := d.splitTableName(tableName)
	rows, err := tx.(*sql.Tx).Query(
		"SELECT column_name FROM information_schema.columns WHERE table_schema = ? AND table_name = ? ORDER BY ordinal_position;",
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
func (d *MySQLDBEngine) GetRawConnection() interface{} {
	return d.db
}

// database/sql.DB is safe for concurrent use; each Begin/Query checks out its
// own connection from the pool. No driver-level serialization needed.
func (d *MySQLDBEngine) ConcurrencyLock()   {}
func (d *MySQLDBEngine) ConcurrencyUnlock() {}
