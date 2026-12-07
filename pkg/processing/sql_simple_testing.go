package processing

import (
	"fmt"

	pongo2 "github.com/flosch/pongo2/v6"
	"github.com/go-teal/teal/pkg/core"
	"github.com/go-teal/teal/pkg/models"
	"github.com/go-teal/teal/pkg/tracing"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

type SQLModelTestCase struct {
	descriptor *models.SQLModelTestDescriptor
	functions  pongo2.Context
}

func InitSQLModelTesting(descriptor *models.SQLModelTestDescriptor) ModelTesting {
	return &SQLModelTestCase{
		descriptor: descriptor,
		functions:  make(pongo2.Context),
	}
}

func (mt *SQLModelTestCase) Execute(ctx *TaskContext) (bool, string, error) {

	dbConnection := core.GetInstance().GetDBConnection(mt.descriptor.TestProfile.Connection)

	sqlTestTemplate, err := pongo2.FromString(mt.descriptor.CountTestSQL)
	if err != nil {
		log.Error().Caller().Stack().Str("taskId", ctx.TaskID).Str("taskUUID", ctx.TaskUUID).Err(err).Str("sql", mt.descriptor.CountTestSQL).Msg("Failed to parse test SQL template")
		return false, mt.descriptor.Name, err
	}

	context := MergePongo2Context(
		FromConnectionContext(dbConnection, nil, mt.descriptor.Name, make(pongo2.Context)),
		FromTaskContextPongo2(ctx),
	)
	sqlQuery, err := sqlTestTemplate.Execute(context)

	if err != nil {
		log.Error().Caller().Stack().Str("taskId", ctx.TaskID).Str("taskUUID", ctx.TaskUUID).Err(err).Str("sql", mt.descriptor.CountTestSQL).Msg("Failed to execute test SQL template")
		return false, mt.descriptor.Name, err
	}

	trace.SpanFromContext(ctx.Context()).SetAttributes(
		attribute.String("teal.db.connection", mt.descriptor.TestProfile.Connection),
		attribute.String("db.query.text", tracing.TruncateSQL(sqlQuery, tracing.DefaultMaxSQLBytes)),
	)

	msg, err := dbConnection.SimpleTest(sqlQuery)

	if err != nil {
		return false, mt.descriptor.Name, err
	}

	if msg != "" {
		return false, mt.descriptor.Name, fmt.Errorf("count test failed: %s", msg)
	}

	return true, mt.descriptor.Name, nil
}

// GetDescriptor implements ModelTesting.
func (mt *SQLModelTestCase) GetDescriptor() any {
	return mt.descriptor
}
