package drivers

import (
	"database/sql"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-teal/gota/dataframe"
	"github.com/go-teal/gota/series"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
)

// unwrapClickHouseType strips Nullable(...) and LowCardinality(...) wrappers
// from a ClickHouse type name so the underlying base type can be classified.
func unwrapClickHouseType(dbTypeName string) string {
	t := strings.TrimSpace(dbTypeName)
	for {
		switch {
		case strings.HasPrefix(t, "Nullable(") && strings.HasSuffix(t, ")"):
			t = strings.TrimSpace(t[len("Nullable(") : len(t)-1])
		case strings.HasPrefix(t, "LowCardinality(") && strings.HasSuffix(t, ")"):
			t = strings.TrimSpace(t[len("LowCardinality(") : len(t)-1])
		default:
			return t
		}
	}
}

// clickHouseColumnSeriesType maps a ClickHouse DatabaseTypeName to the
// corresponding gota series.Type.
func clickHouseColumnSeriesType(dbTypeName string) series.Type {
	base := unwrapClickHouseType(dbTypeName)
	upper := strings.ToUpper(base)

	switch upper {
	case "INT8", "INT16", "INT32", "INT64",
		"UINT8", "UINT16", "UINT32", "UINT64":
		return series.Int
	case "FLOAT32", "FLOAT64":
		return series.Float
	case "BOOL", "BOOLEAN":
		return series.Bool
	}

	if strings.HasPrefix(upper, "DECIMAL") {
		return series.Float
	}
	return series.String
}

// clickHouseColumnDDLType maps a gota series.Type to a Nullable ClickHouse DDL
// column type for temporary tables created by PersistDataFrame.
func clickHouseColumnDDLType(colType series.Type) (string, error) {
	switch colType {
	case series.String:
		return "Nullable(String)", nil
	case series.Float:
		return "Nullable(Float64)", nil
	case series.Int:
		return "Nullable(Int64)", nil
	case series.Bool:
		return "Nullable(Bool)", nil
	default:
		return "", fmt.Errorf("type %s not implemented", colType)
	}
}

func derefAny(v any) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	for rv.Kind() == reflect.Ptr {
		if rv.IsNil() {
			return nil
		}
		rv = rv.Elem()
	}
	return rv.Interface()
}

func clickHouseAnyToInt(v any) int {
	v = derefAny(v)
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case int:
		return x
	case int8:
		return int(x)
	case int16:
		return int(x)
	case int32:
		return int(x)
	case int64:
		return int(x)
	case uint:
		return int(x)
	case uint8:
		return int(x)
	case uint16:
		return int(x)
	case uint32:
		return int(x)
	case uint64:
		if x > math.MaxInt {
			return math.MaxInt
		}
		return int(x)
	case float32:
		return int(x)
	case float64:
		return int(x)
	case string:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return int(parsed)
		}
		return 0
	case []byte:
		if parsed, err := strconv.ParseInt(strings.TrimSpace(string(x)), 10, 64); err == nil {
			return int(parsed)
		}
		return 0
	default:
		return 0
	}
}

func clickHouseAnyToFloat(v any) float64 {
	v = derefAny(v)
	if v == nil {
		return 0
	}
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case decimal.Decimal:
		f, _ := x.Float64()
		return f
	case string:
		// clickhouse-go's stdRows converts driver.Valuer types (including
		// shopspring/decimal.Decimal for ClickHouse Decimal columns) to string.
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f
		}
		return 0
	case []byte:
		if f, err := strconv.ParseFloat(strings.TrimSpace(string(x)), 64); err == nil {
			return f
		}
		return 0
	case int:
		return float64(x)
	case int8:
		return float64(x)
	case int16:
		return float64(x)
	case int32:
		return float64(x)
	case int64:
		return float64(x)
	case uint8:
		return float64(x)
	case uint16:
		return float64(x)
	case uint32:
		return float64(x)
	case uint64:
		return float64(x)
	default:
		return 0
	}
}

func clickHouseAnyToBool(v any) bool {
	v = derefAny(v)
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case uint8:
		return x != 0
	case int8:
		return x != 0
	case int:
		return x != 0
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		return err == nil && b
	case []byte:
		b, err := strconv.ParseBool(strings.TrimSpace(string(x)))
		return err == nil && b
	default:
		return false
	}
}

func clickHouseAnyToString(v any) string {
	v = derefAny(v)
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	case time.Time:
		return x.Format(time.RFC3339)
	case decimal.Decimal:
		return x.String()
	case big.Int:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}

// ToDataFrame implements DBDriver.
func (d *ClickHouseDBEngine) ToDataFrame(sqlQuery string) (*dataframe.DataFrame, error) {
	rows, err := d.db.Query(sqlQuery)
	if err != nil {
		log.Error().Caller().Stack().Err(err).Str("sql", sqlQuery).Msg("Failed to execute ClickHouse SQL query")
		return nil, err
	}
	defer rows.Close()

	columnTypes, err := rows.ColumnTypes()
	if err != nil {
		log.Error().Caller().Stack().Err(err).Msg("Can not extract ClickHouse column types")
		return nil, err
	}
	log.Debug().Any("column types", columnTypesToString(columnTypes)).Send()

	colSeriesTypes := make([]series.Type, len(columnTypes))
	seriesData := make([]interface{}, len(columnTypes))
	for i, c := range columnTypes {
		st := clickHouseColumnSeriesType(c.DatabaseTypeName())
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

	rawVals := make([]any, len(columnTypes))
	scanDest := make([]any, len(columnTypes))
	for i := range rawVals {
		scanDest[i] = &rawVals[i]
	}

	for rows.Next() {
		for i := range rawVals {
			rawVals[i] = nil
		}
		if err := rows.Scan(scanDest...); err != nil {
			log.Error().Caller().Stack().Err(err).Msg("ClickHouse Scan error")
			return nil, err
		}

		for i, st := range colSeriesTypes {
			switch st {
			case series.Int:
				sd := seriesData[i].([]int)
				sd = append(sd, clickHouseAnyToInt(rawVals[i]))
				seriesData[i] = sd
			case series.Float:
				sd := seriesData[i].([]float64)
				sd = append(sd, clickHouseAnyToFloat(rawVals[i]))
				seriesData[i] = sd
			case series.Bool:
				sd := seriesData[i].([]bool)
				sd = append(sd, clickHouseAnyToBool(rawVals[i]))
				seriesData[i] = sd
			default:
				sd := seriesData[i].([]string)
				sd = append(sd, clickHouseAnyToString(rawVals[i]))
				seriesData[i] = sd
			}
		}
	}

	if err := rows.Err(); err != nil {
		log.Error().Caller().Stack().Err(err).Msg("ClickHouse rows iteration error")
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
func (d *ClickHouseDBEngine) PersistDataFrame(tx interface{}, name string, df *dataframe.DataFrame) error {
	log.Debug().Str("name", name).Msg("Persisting DataFrame to ClickHouse")
	colTypes := df.Types()
	colNames := df.Names()
	if len(colNames) == 0 {
		return fmt.Errorf("cannot persist dataframe %q with zero columns", name)
	}

	quotedTable := quoteClickHouseIdentifier(name)
	quotedCols := make([]string, len(colNames))
	columnsDDL := make([]string, len(colNames))
	for i, colName := range colNames {
		ddlType, err := clickHouseColumnDDLType(colTypes[i])
		if err != nil {
			return err
		}
		quotedCols[i] = quoteClickHouseIdentifier(colName)
		columnsDDL[i] = fmt.Sprintf("\t%s %s", quotedCols[i], ddlType)
	}

	sqlTx := tx.(*sql.Tx)

	// ClickHouse requires one statement per Exec call.
	dropSQL := fmt.Sprintf("DROP TEMPORARY TABLE IF EXISTS %s", quotedTable)
	if _, err := sqlTx.Exec(dropSQL); err != nil {
		return err
	}

	createSQL := fmt.Sprintf(
		"CREATE TEMPORARY TABLE %s (\n%s\n) ENGINE = Memory",
		quotedTable,
		strings.Join(columnsDDL, ",\n"),
	)
	log.Debug().Str("sql", createSQL).Str("name", name).Msg("Creating ClickHouse temporary table for dataframe persistence")
	if _, err := sqlTx.Exec(createSQL); err != nil {
		return err
	}

	nRows, _ := df.Dims()
	if nRows == 0 {
		return nil
	}

	maxRowsPerBatch := 500
	rowPlaceholder := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(colNames)), ", ") + ")"
	insertPrefix := fmt.Sprintf("INSERT INTO %s (%s) VALUES ", quotedTable, strings.Join(quotedCols, ", "))

	for start := 0; start < nRows; start += maxRowsPerBatch {
		end := start + maxRowsPerBatch
		if end > nRows {
			end = nRows
		}
		batchSize := end - start

		placeholders := make([]string, batchSize)
		args := make([]any, 0, batchSize*len(colNames))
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
					args = append(args, int64(val))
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
