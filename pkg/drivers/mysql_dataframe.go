package drivers

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/go-teal/gota/dataframe"
	"github.com/go-teal/gota/series"
	"github.com/rs/zerolog/log"
)

// mysqlColumnSeriesType maps a go-sql-driver/mysql DatabaseTypeName to the
// corresponding gota series.Type.
func mysqlColumnSeriesType(dbTypeName string) series.Type {
	switch strings.ToUpper(dbTypeName) {
	case "TINYINT", "SMALLINT", "MEDIUMINT", "INT", "INTEGER", "BIGINT", "YEAR",
		"UNSIGNED TINYINT", "UNSIGNED SMALLINT", "UNSIGNED MEDIUMINT", "UNSIGNED INT", "UNSIGNED BIGINT":
		return series.Int
	case "FLOAT", "DOUBLE", "DECIMAL", "NEWDECIMAL", "NUMERIC":
		return series.Float
	case "BOOL", "BOOLEAN":
		return series.Bool
	default:
		return series.String
	}
}

// mysqlColumnDDLType maps a gota series.Type to a MySQL DDL column type for
// temporary tables created by PersistDataFrame.
func mysqlColumnDDLType(colType series.Type) (string, error) {
	switch colType {
	case series.String:
		return "TEXT", nil
	case series.Float:
		return "DOUBLE", nil
	case series.Int:
		return "BIGINT", nil
	case series.Bool:
		return "BOOLEAN", nil
	default:
		return "", fmt.Errorf("type %s not implemented", colType)
	}
}

// ToDataFrame implements DBDriver.
func (d *MySQLDBEngine) ToDataFrame(sqlQuery string) (*dataframe.DataFrame, error) {
	rows, err := d.db.Query(sqlQuery)
	if err != nil {
		log.Error().Caller().Stack().Err(err).Str("sql", sqlQuery).Msg("Failed to execute SQL query")
		return nil, err
	}
	defer rows.Close()

	columnTypes, err := rows.ColumnTypes()
	if err != nil {
		log.Error().Caller().Stack().Err(err).Msg("Can not extract column types")
		return nil, err
	}
	log.Debug().Any("column types", columnTypesToString(columnTypes)).Send()

	colSeriesTypes := make([]series.Type, len(columnTypes))
	seriesData := make([]interface{}, len(columnTypes))
	for i, c := range columnTypes {
		st := mysqlColumnSeriesType(c.DatabaseTypeName())
		colSeriesTypes[i] = st
		switch st {
		case series.Int:
			// gota's series.New only understands []int (see issue #005).
			seriesData[i] = make([]int, 0)
		case series.Float:
			seriesData[i] = make([]float64, 0)
		case series.Bool:
			seriesData[i] = make([]bool, 0)
		default:
			seriesData[i] = make([]string, 0)
		}
	}

	for rows.Next() {
		safeData := make([]interface{}, len(columnTypes))
		for i, st := range colSeriesTypes {
			switch st {
			case series.Int:
				safeData[i] = &sql.NullInt64{}
			case series.Float:
				safeData[i] = &sql.NullFloat64{}
			case series.Bool:
				safeData[i] = &sql.NullBool{}
			default:
				safeData[i] = &sql.NullString{}
			}
		}

		if err := rows.Scan(safeData...); err != nil {
			log.Error().Caller().Stack().Err(err).Msg("MySQL Scan error")
			return nil, err
		}

		for i, st := range colSeriesTypes {
			switch st {
			case series.Int:
				sd := seriesData[i].([]int)
				val := safeData[i].(*sql.NullInt64)
				sd = append(sd, int(val.Int64))
				seriesData[i] = sd
			case series.Float:
				sd := seriesData[i].([]float64)
				val := safeData[i].(*sql.NullFloat64)
				sd = append(sd, val.Float64)
				seriesData[i] = sd
			case series.Bool:
				sd := seriesData[i].([]bool)
				val := safeData[i].(*sql.NullBool)
				sd = append(sd, val.Bool)
				seriesData[i] = sd
			default:
				sd := seriesData[i].([]string)
				val := safeData[i].(*sql.NullString)
				sd = append(sd, val.String)
				seriesData[i] = sd
			}
		}
	}

	if err := rows.Err(); err != nil {
		log.Error().Caller().Stack().Err(err).Msg("MySQL rows iteration error")
		return nil, err
	}

	dFseries := make([]series.Series, len(columnTypes))
	for i, c := range columnTypes {
		dFseries[i] = series.New(seriesData[i], colSeriesTypes[i], c.Name())
	}

	df := dataframe.New(dFseries...)
	return &df, nil
}

// PersistDataFrame implements DBDriver.
func (d *MySQLDBEngine) PersistDataFrame(tx interface{}, name string, df *dataframe.DataFrame) error {
	log.Debug().Str("name", name).Msg("Persisting DataFrame")
	colTypes := df.Types()
	colNames := df.Names()
	if len(colNames) == 0 {
		return fmt.Errorf("cannot persist dataframe %q with zero columns", name)
	}

	quotedTable := quoteMySQLIdentifier(name)
	quotedCols := make([]string, len(colNames))
	columnsDDL := make([]string, len(colNames))
	for i, colName := range colNames {
		ddlType, err := mysqlColumnDDLType(colTypes[i])
		if err != nil {
			return err
		}
		quotedCols[i] = quoteMySQLIdentifier(colName)
		columnsDDL[i] = fmt.Sprintf("\t%s %s", quotedCols[i], ddlType)
	}

	sqlTx := tx.(*sql.Tx)
	createSQL := fmt.Sprintf(
		"DROP TEMPORARY TABLE IF EXISTS %s;\nCREATE TEMPORARY TABLE %s (\n%s\n);",
		quotedTable,
		quotedTable,
		strings.Join(columnsDDL, ",\n"),
	)
	log.Debug().Str("sql", createSQL).Str("name", name).Msg("Creating temporary table for dataframe persistence")
	if _, err := sqlTx.Exec(createSQL); err != nil {
		return err
	}

	nRows, _ := df.Dims()
	if nRows == 0 {
		return nil
	}

	// Keep each batch well under MySQL's 65535 placeholder limit.
	maxRowsPerBatch := 60000 / len(colNames)
	if maxRowsPerBatch > 500 {
		maxRowsPerBatch = 500
	}
	if maxRowsPerBatch < 1 {
		maxRowsPerBatch = 1
	}

	rowPlaceholder := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(colNames)), ", ") + ")"
	insertPrefix := fmt.Sprintf("INSERT INTO %s (%s) VALUES ", quotedTable, strings.Join(quotedCols, ", "))

	for start := 0; start < nRows; start += maxRowsPerBatch {
		end := start + maxRowsPerBatch
		if end > nRows {
			end = nRows
		}
		batchSize := end - start

		placeholders := make([]string, batchSize)
		args := make([]interface{}, 0, batchSize*len(colNames))
		for rowIdx := start; rowIdx < end; rowIdx++ {
			placeholders[rowIdx-start] = rowPlaceholder
			for colIdx, colType := range colTypes {
				elem := df.Elem(rowIdx, colIdx)
				if elem.IsNA() {
					args = append(args, nil)
					continue
				}
				switch colType {
				case series.String:
					args = append(args, elem.String())
				case series.Float:
					args = append(args, elem.Float())
				case series.Int:
					val, err := elem.Int()
					if err != nil {
						log.Error().Caller().Stack().Err(err).Msg("elem.Int() failed")
						return err
					}
					args = append(args, val)
				case series.Bool:
					val, err := elem.Bool()
					if err != nil {
						log.Error().Caller().Stack().Err(err).Msg("elem.Bool() failed")
						return err
					}
					args = append(args, val)
				default:
					return fmt.Errorf("type %s not implemented", colType)
				}
			}
		}

		insertSQL := insertPrefix + strings.Join(placeholders, ", ")
		if _, err := sqlTx.Exec(insertSQL, args...); err != nil {
			return err
		}
	}

	return nil
}
