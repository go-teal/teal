package processing

import (
	"fmt"
	"strings"
	"time"

	pongo2 "github.com/flosch/pongo2/v6"
	"github.com/go-teal/gota/dataframe"
	"github.com/go-teal/teal/pkg/configs"
	"github.com/go-teal/teal/pkg/core"
	"github.com/go-teal/teal/pkg/models"
	"github.com/go-teal/teal/pkg/tracing"

	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type SQLModelAsset struct {
	descriptor *models.SQLModelDescriptor
	functions  pongo2.Context
}

func InitSQLModelAsset(descriptor *models.SQLModelDescriptor) Asset {
	return &SQLModelAsset{
		descriptor: descriptor,
		functions:  make(pongo2.Context),
	}
}

// GetName implements Asset.
func (s *SQLModelAsset) GetName() string {
	return s.descriptor.Name
}

// GetDescriptor implements Asset.
func (s *SQLModelAsset) GetDescriptor() any {
	return s.descriptor
}

// GetDownstrem implements Asset.
func (s *SQLModelAsset) GetDownstreams() []string {
	return s.descriptor.Downstreams
}

// GetUpstream implements Asset.
func (s *SQLModelAsset) GetUpstreams() []string {
	return s.descriptor.Upstreams
}

// Execute implements Asset.
func (s *SQLModelAsset) Execute(ctx *TaskContext) (interface{}, error) {
	trace.SpanFromContext(ctx.Context()).SetAttributes(
		attribute.String("teal.asset.type", "sql"),
		attribute.String("teal.asset.materialization", string(s.descriptor.ModelProfile.Materialization)),
		attribute.String("teal.db.connection", s.descriptor.ModelProfile.Connection),
	)

	var data *dataframe.DataFrame
	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)

	dbConnection.ConcurrencyLock()
	defer dbConnection.ConcurrencyUnlock()

	log.Debug().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Str("connection", s.descriptor.ModelProfile.Connection).
		Msg("Executing asset")
	log.Debug().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Msgf("input params: %v", ctx.Input)

	tx, err := dbConnection.Begin()
	if err != nil {
		log.Error().Caller().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to begin transaction")
		defer dbConnection.Rollback(tx)
		return nil, err
	}

	isSchemaExists := dbConnection.CheckSchemaExists(tx, s.descriptor.Name)

	if !isSchemaExists {
		splitted := strings.Split(s.descriptor.Name, ".")
		log.Info().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Msgf("Schema %s does not exist", splitted[0])
		err = dbConnection.CreateSchema(tx, splitted[0])
		if err != nil {
			defer dbConnection.Rollback(tx)
			log.Error().Caller().
				Str("taskId", ctx.TaskID).
				Str("taskUUID", ctx.TaskUUID).
				Str("assetName", s.descriptor.Name).
				Err(err).
				Msg("Failed to create schema")

			return nil, err
		}
	}

	isTableExists := dbConnection.CheckTableExists(tx, s.descriptor.Name)

	err = dbConnection.Commit(tx)

	if err != nil {
		log.Error().Caller().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to create schema or table")
		defer dbConnection.Rollback(tx)
		return nil, err
	}

	switch s.descriptor.ModelProfile.Materialization {
	case configs.MAT_INCREMENTAL:
		if s.descriptor.ModelProfile.PersistInputs {
			err := s.persistInputs(ctx)
			if err != nil {
				log.Error().Caller().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Str("assetName", s.descriptor.Name).
					Err(err).
					Msg("Failed to persist inputs")
				return nil, err
			}
		}
		if s.descriptor.ModelProfile.IsDataFramed {
			data, err = s.getDataFrame(ctx, isTableExists)
			if err != nil {
				return nil, err
			}
		}

		if !isTableExists {
			err = s.createTable(ctx)
		} else {
			err = s.insertToTable(ctx)
		}

	case configs.MAT_TABLE:

		if !isTableExists {
			if s.descriptor.ModelProfile.PersistInputs {
				err := s.persistInputs(ctx)
				if err != nil {
					log.Error().Caller().
						Err(err).
						Msg("Failed to persist inputs")
					return nil, err
				}
			}
			if s.descriptor.ModelProfile.IsDataFramed {
				log.Warn().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Str("assetName", s.descriptor.Name).
					Msg("Dataframe can slow this operation, considner custom or incremental materialization")
				data, err = s.getDataFrame(ctx, false)
				if err != nil {
					return nil, err
				}
			}
			err = s.createTable(ctx)
		} else {
			if err = s.truncateTable(ctx); err == nil {
				log.Debug().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Str("assetName", s.descriptor.Name).
					Msg("table has been truncated")
				if s.descriptor.ModelProfile.PersistInputs {
					err := s.persistInputs(ctx)
					if err != nil {
						log.Error().Caller().
							Err(err).
							Msg("Failed to persist inputs")
						return nil, err
					}
				}
				if s.descriptor.ModelProfile.IsDataFramed {
					log.Warn().
						Str("taskId", ctx.TaskID).
						Str("taskUUID", ctx.TaskUUID).
						Str("assetName", s.descriptor.Name).
						Msg("Dataframe can slow this operation, considner custom or incremental materialization")
					data, err = s.getDataFrame(ctx, false)
					if err != nil {
						return nil, err
					}
				}
				err = s.insertToTable(ctx)

				if err != nil {
					defer dbConnection.Rollback(tx)
					log.Error().Caller().
						Str("taskId", ctx.TaskID).
						Str("taskUUID", ctx.TaskUUID).
						Str("assetName", s.descriptor.Name).
						Err(err).
						Msg("Failed to insert to table")
					return nil, err
				}
			} else {
				log.Error().Caller().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Str("assetName", s.descriptor.Name).
					Err(err).
					Msg("Failed to truncate table")
				return nil, err
			}
		}
	case configs.MAT_VIEW:

		if s.descriptor.ModelProfile.PersistInputs {
			err := s.persistInputs(ctx)
			if err != nil {
				defer dbConnection.Rollback(tx)
				log.Error().Caller().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Err(err).
					Msg("Failed to persist inputs")
				return nil, err
			}
		}

		if s.descriptor.ModelProfile.IsDataFramed {
			log.Warn().
				Str("taskId", ctx.TaskID).
				Str("taskUUID", ctx.TaskUUID).
				Str("assetName", s.descriptor.Name).
				Msg("Dataframe can slow this operation, considner custom or incremental materialization")
			data, err = s.getDataFrame(ctx, false)
			if err != nil {
				return nil, err
			}
		}
		if !isTableExists {
			err = s.createView(ctx)
		}
	case configs.MAT_CUSTOM:

		if s.descriptor.ModelProfile.PersistInputs {
			err := s.persistInputs(ctx)
			if err != nil {
				log.Error().Caller().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Str("assetName", s.descriptor.Name).
					Err(err).
					Msg("Failed to persist inputs")
				return nil, err
			}
		}

		if s.descriptor.ModelProfile.IsDataFramed {
			data, err = s.getDataFrame(ctx, false)
			if err != nil {
				return nil, err
			}
		} else {
			err = s.customQuery(ctx)
		}
	case configs.MAT_RAW:
		panic("SQL Model can not be raw")
	}

	return data, err
}

// RunTests implements Asset.
func (s *SQLModelAsset) RunTests(ctx *TaskContext, testsMap map[string]ModelTesting) []TestResult {
	results := make([]TestResult, 0)

	if len(s.descriptor.ModelProfile.Tests) == 0 {
		return results
	}

	log.Info().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Msgf("Testing %s", s.descriptor.Name)
	for _, testConfig := range s.descriptor.ModelProfile.Tests {
		startTime := time.Now()
		result := TestResult{
			TestName: testConfig.Name,
		}

		testCtx, testSpan := tracing.Tracer().Start(
			ctx.Context(),
			"teal.test "+testConfig.Name,
			trace.WithSpanKind(trace.SpanKindInternal),
			trace.WithAttributes(
				attribute.String("teal.asset.name", s.descriptor.Name),
				attribute.String("teal.test.name", testConfig.Name),
				attribute.String("teal.test.scope", "asset"),
			),
		)
		childTaskCtx := &TaskContext{
			TaskID:       ctx.TaskID,
			TaskUUID:     ctx.TaskUUID,
			InstanceName: ctx.InstanceName,
			InstanceUUID: ctx.InstanceUUID,
			Input:        ctx.Input,
			Ctx:          testCtx,
		}

		if testCase, ok := testsMap[testConfig.Name]; ok {
			status, testName, err := testCase.Execute(childTaskCtx)
			result.DurationMs = time.Since(startTime).Milliseconds()

			if status {
				result.Status = TestStatusSuccess
				result.Message = testName
				testSpan.SetAttributes(attribute.String("teal.test.status", string(result.Status)))
				log.Info().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Str("assetName", s.descriptor.Name).
					Str("testName", testName).
					Int64("durationMs", result.DurationMs).
					Msg("Success")
			} else {
				result.Status = TestStatusFailed
				result.Error = err
				result.Message = testName
				testSpan.SetAttributes(attribute.String("teal.test.status", string(result.Status)))
				if err != nil {
					testSpan.RecordError(err)
					testSpan.SetStatus(codes.Error, err.Error())
				} else {
					testSpan.SetStatus(codes.Error, "test failed")
				}
				log.Error().
					Str("taskId", ctx.TaskID).
					Str("taskUUID", ctx.TaskUUID).
					Str("assetName", s.descriptor.Name).
					Str("testName", testName).
					Err(err).
					Int64("durationMs", result.DurationMs).
					Msg("Failed")
			}
		} else {
			result.Status = TestStatusNotFound
			result.DurationMs = time.Since(startTime).Milliseconds()
			result.Message = fmt.Sprintf("Test %s not found", testConfig.Name)
			testSpan.SetAttributes(attribute.String("teal.test.status", string(result.Status)))
			log.Warn().
				Str("taskId", ctx.TaskID).
				Str("taskUUID", ctx.TaskUUID).
				Str("assetName", s.descriptor.Name).
				Msg(result.Message)
		}
		testSpan.End()

		results = append(results, result)
	}

	return results
}

func (s *SQLModelAsset) startSQLSpan(ctx *TaskContext, op string) (trace.Span, func(error)) {
	_, span := tracing.Tracer().Start(
		ctx.Context(),
		"teal.sql."+op,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			attribute.String("teal.asset.name", s.descriptor.Name),
			attribute.String("teal.sql.operation", op),
			attribute.String("teal.db.connection", s.descriptor.ModelProfile.Connection),
		),
	)
	return span, func(err error) {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}
}

func (s *SQLModelAsset) createView(ctx *TaskContext) (retErr error) {
	span, endSpan := s.startSQLSpan(ctx, "create_view")
	defer func() { endSpan(retErr) }()

	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)

	tx, err := dbConnection.Begin()
	if err != nil {
		log.Error().Caller().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to begin transaction")
		defer dbConnection.Rollback(tx)
		return err
	}

	createViewSQLTemplate, err := pongo2.FromString(s.descriptor.CreateViewSQL)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", s.descriptor.CreateViewSQL).
			Err(err).
			Msg("Failed to parse view SQL")
		return err
	}

	context := MergePongo2Context(
		FromConnectionContext(dbConnection, tx, s.descriptor.Name, s.functions),
		FromTaskContextPongo2(ctx),
	)
	sqlQuery, err := createViewSQLTemplate.Execute(context)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to render view SQL")
		return err
	}
	span.SetAttributes(attribute.String("db.query.text", tracing.TruncateSQL(sqlQuery, tracing.DefaultMaxSQLBytes)))
	err = dbConnection.Exec(tx, sqlQuery)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to create view")
		return err
	}
	log.Debug().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Str("sql", sqlQuery).
		Msg("View created successfully")
	return dbConnection.Commit(tx)
}

func (s *SQLModelAsset) createTable(ctx *TaskContext) (retErr error) {
	span, endSpan := s.startSQLSpan(ctx, "create_table")
	defer func() { endSpan(retErr) }()

	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)

	tx, err := dbConnection.Begin()
	if err != nil {
		log.Error().Caller().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to begin transaction")
		defer dbConnection.Rollback(tx)
		return err
	}

	s.functions["IsIncremental"] = func() bool {
		return false
	}

	createTableSQLTempl, err := pongo2.FromString(s.descriptor.CreateTableSQL)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", s.descriptor.CreateTableSQL).
			Err(err).
			Msg("Failed to parse table SQL template")
		return err
	}

	context := MergePongo2Context(
		FromConnectionContext(dbConnection, tx, s.descriptor.Name, s.functions),
		FromTaskContextPongo2(ctx),
	)
	sqlQuery, err := createTableSQLTempl.Execute(context)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to execute table SQL template")
		return err
	}
	span.SetAttributes(attribute.String("db.query.text", tracing.TruncateSQL(sqlQuery, tracing.DefaultMaxSQLBytes)))
	err = dbConnection.Exec(tx, sqlQuery)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to create table")
		return err
	}
	log.Debug().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Str("sql", sqlQuery).
		Msg("Table created successfully")
	return dbConnection.Commit(tx)
}

func (s *SQLModelAsset) truncateTable(ctx *TaskContext) (retErr error) {
	span, endSpan := s.startSQLSpan(ctx, "truncate_table")
	defer func() { endSpan(retErr) }()

	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)

	tx, err := dbConnection.Begin()
	if err != nil {
		log.Error().Caller().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to begin transaction")
		defer dbConnection.Rollback(tx)
		return err
	}

	span.SetAttributes(attribute.String("db.query.text", tracing.TruncateSQL(s.descriptor.TruncateTableSQL, tracing.DefaultMaxSQLBytes)))
	err = dbConnection.Exec(tx, s.descriptor.TruncateTableSQL)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to run truncate")
		return err
	}
	log.Debug().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Str("sql", s.descriptor.TruncateTableSQL).
		Msg("Table truncated successfully")
	return dbConnection.Commit(tx)
}

func (s *SQLModelAsset) customQuery(ctx *TaskContext) (retErr error) {
	span, endSpan := s.startSQLSpan(ctx, "custom")
	defer func() { endSpan(retErr) }()

	s.functions["IsIncremental"] = func() bool {
		return s.descriptor.ModelProfile.Materialization == configs.MAT_INCREMENTAL
	}

	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)

	tx, err := dbConnection.Begin()
	if err != nil {
		log.Error().Caller().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to begin transaction")
		defer dbConnection.Rollback(tx)
		return err
	}

	simleSQLQueryTemplate, err := pongo2.FromString(s.descriptor.RawSQL)
	if err != nil {
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", s.descriptor.RawSQL).
			Err(err).
			Msg("Failed to parse asset query")
		return err
	}
	context := MergePongo2Context(
		FromConnectionContext(dbConnection, nil, s.descriptor.Name, s.functions),
		FromTaskContextPongo2(ctx),
	)
	sqlQuery, err := simleSQLQueryTemplate.Execute(context)
	if err != nil {
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to render template")
		return err
	}
	span.SetAttributes(attribute.String("db.query.text", tracing.TruncateSQL(sqlQuery, tracing.DefaultMaxSQLBytes)))
	err = dbConnection.Exec(tx, sqlQuery)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to run a custom query")
		return err
	}
	log.Debug().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Str("sql", sqlQuery).
		Msg("Custom query executed successfully")
	return dbConnection.Commit(tx)
}

func (s *SQLModelAsset) insertToTable(ctx *TaskContext) (retErr error) {
	span, endSpan := s.startSQLSpan(ctx, "insert")
	defer func() { endSpan(retErr) }()

	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)

	tx, err := dbConnection.Begin()
	if err != nil {
		log.Error().Caller().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to begin transaction")
		defer dbConnection.Rollback(tx)
		return err
	}

	s.functions["IsIncremental"] = func() bool {
		return s.descriptor.ModelProfile.Materialization == configs.MAT_INCREMENTAL
	}

	runSQLTemplate, err := pongo2.FromString(s.descriptor.InsertSQL)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", s.descriptor.InsertSQL).
			Err(err).
			Msg("Failed to parse insert SQL template")
		return err
	}

	context := MergePongo2Context(
		FromConnectionContext(dbConnection, tx, s.descriptor.Name, s.functions),
		FromTaskContextPongo2(ctx),
	)
	sqlQuery, err := runSQLTemplate.Execute(context)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to render insert SQL template")
		return err
	}
	span.SetAttributes(attribute.String("db.query.text", tracing.TruncateSQL(sqlQuery, tracing.DefaultMaxSQLBytes)))
	err = dbConnection.Exec(tx, sqlQuery)
	if err != nil {
		defer dbConnection.Rollback(tx)
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to insert")
		return err
	}
	log.Debug().
		Str("taskId", ctx.TaskID).
		Str("taskUUID", ctx.TaskUUID).
		Str("assetName", s.descriptor.Name).
		Str("sql", sqlQuery).
		Msg("Insert executed successfully")
	return dbConnection.Commit(tx)
}

func (s *SQLModelAsset) getDataFrame(ctx *TaskContext, isIncremental bool) (retData *dataframe.DataFrame, retErr error) {
	span, endSpan := s.startSQLSpan(ctx, "dataframe")
	defer func() { endSpan(retErr) }()

	s.functions["IsIncremental"] = func() bool {
		return isIncremental
	}

	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)
	simleSQLQueryTemplate, err := pongo2.FromString(s.descriptor.RawSQL)
	if err != nil {
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", s.descriptor.RawSQL).
			Err(err).
			Msg("Failed to parse asset query")
		return nil, err
	}
	context := MergePongo2Context(
		FromConnectionContext(dbConnection, nil, s.descriptor.Name, s.functions),
		FromTaskContextPongo2(ctx),
	)
	sqlQuery, err := simleSQLQueryTemplate.Execute(context)
	if err != nil {
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to render template")
		return nil, err
	}

	span.SetAttributes(attribute.String("db.query.text", tracing.TruncateSQL(sqlQuery, tracing.DefaultMaxSQLBytes)))
	data, err := dbConnection.ToDataFrame(sqlQuery)
	if err != nil {
		log.Error().Caller().Stack().
			Str("taskId", ctx.TaskID).
			Str("taskUUID", ctx.TaskUUID).
			Str("assetName", s.descriptor.Name).
			Str("sql", sqlQuery).
			Err(err).
			Msg("Failed to create a DataFrame")
		return nil, err
	}
	return data, nil
}

func (s *SQLModelAsset) persistInputs(ctx *TaskContext) (retErr error) {
	_, endSpan := s.startSQLSpan(ctx, "persist_inputs")
	defer func() { endSpan(retErr) }()

	inputs := ctx.Input
	dbConnection := core.GetInstance().GetDBConnection(s.descriptor.ModelProfile.Connection)

	tx, err := dbConnection.Begin()
	if err != nil {
		log.Error().Caller().
			Str("assetName", s.descriptor.Name).
			Err(err).
			Msg("Failed to begin transaction")
		defer dbConnection.Rollback(tx)
		return err
	}

	for sourceModelName, inputValue := range inputs {
		switch df := inputValue.(type) {
		case *dataframe.DataFrame:
			if df == nil {
				continue
			}
			// log.Debug().Str("sourceModelName", sourceModelName).Msgf("persisting %v", df)
			tempName := "tmp_" + strings.ReplaceAll(sourceModelName, ".", "_")
			err := dbConnection.PersistDataFrame(tx, tempName, df)
			if err != nil {

				log.Error().Caller().Stack().
					Str("assetName", s.descriptor.Name).
					Str("connection", s.descriptor.ModelProfile.Connection).
					Err(err).
					Msg("Failed to persist inputs")
				defer dbConnection.Rollback(tx)
				return err
			}
		default:
			log.Warn().
				Str("assetName", s.descriptor.Name).
				Str("sourceModelName", sourceModelName).
				Msg("Input is not a *dataframe")
		}
	}
	return dbConnection.Commit(tx)
}
