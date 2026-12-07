package dags

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-teal/teal/pkg/configs"
	"github.com/go-teal/teal/pkg/processing"
	"github.com/go-teal/teal/pkg/tracing"
	"github.com/google/uuid"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	STOP_TASK_ID = "STOP"
)

type DagRoutine struct {
	Name           string
	dag            *ChannelDag
	Asset          processing.Asset
	InputChannels  map[string]chan *TransitionTask
	OutPutChannels map[string]chan *TransitionTask
	config         *configs.Config
	testsMap       map[string]processing.ModelTesting
}

type ChannelDag struct {
	DagInstanceName      string
	DagInstanceUUID      string
	dagGrpah             [][]string
	assetsMap            map[string]processing.Asset
	testsMap             map[string]processing.ModelTesting
	dagRoutineMap        map[string]*DagRoutine
	config               *configs.Config
	completeTasksResults map[string]*taskResult
	numberOfFinalTasks   int
	// mu guards completeTasksResults and each taskResult.results map.
	// Leaf-node goroutines write concurrently when a task completes.
	mu sync.RWMutex
}

type taskResult struct {
	results              map[string]interface{}
	resultChan           chan map[string]interface{}
	remainingTasksNumber *atomic.Int32
	ctx                  context.Context
	span                 trace.Span
	hasErrors            atomic.Bool
}

// Send implements DAG.

func InitChannelDag(dagGrpah [][]string, assetsMap map[string]processing.Asset, config *configs.Config, name string) DAG {
	dag := ChannelDag{
		DagInstanceName:      name,
		DagInstanceUUID:      uuid.New().String(),
		dagGrpah:             dagGrpah,
		assetsMap:            assetsMap,
		dagRoutineMap:        make(map[string]*DagRoutine, len(assetsMap)),
		completeTasksResults: make(map[string]*taskResult),
		config:               config,
	}
	dag.build()
	return &dag
}

func InitChannelDagWithTests(dagGrpah [][]string,
	assetsMap map[string]processing.Asset,
	testsMap map[string]processing.ModelTesting,
	config *configs.Config,
	name string) DAG {
	dag := ChannelDag{
		DagInstanceName:      name,
		DagInstanceUUID:      uuid.New().String(),
		dagGrpah:             dagGrpah,
		assetsMap:            assetsMap,
		testsMap:             testsMap,
		dagRoutineMap:        make(map[string]*DagRoutine, len(assetsMap)),
		completeTasksResults: make(map[string]*taskResult),
		config:               config,
	}
	dag.build()
	return &dag
}

// build implements DAG.
func (dag *ChannelDag) build() {
	dag.numberOfFinalTasks = 0
	for _, taskGroup := range dag.dagGrpah {
		for _, task := range taskGroup {
			if len(dag.assetsMap[task].GetDownstreams()) == 0 {
				dag.numberOfFinalTasks++
			}
			dag.dagRoutineMap[task] = initDagRoutine(dag, dag.assetsMap[task], dag.dagRoutineMap, dag.testsMap, dag.config)
		}
	}
}

// Run implements DAG.
func (dag *ChannelDag) Run() *sync.WaitGroup {
	var wg sync.WaitGroup
	for _, taskGroup := range dag.dagGrpah {
		for _, task := range taskGroup {
			wg.Add(1)
			go dag.dagRoutineMap[task].run(&wg)
		}
	}
	return &wg
}

type TransitionTask struct {
	TaskID       string
	TaskUUID     string
	Data         interface{}
	StopSignal   bool
	IngoreSignal bool
	Ctx          context.Context
}

func initDagRoutine(dag *ChannelDag,
	asset processing.Asset,
	channelAssets map[string]*DagRoutine,
	testsMap map[string]processing.ModelTesting,
	config *configs.Config) *DagRoutine {
	channelAsset := DagRoutine{
		dag:      dag,
		Name:     asset.GetName(),
		Asset:    asset,
		config:   config,
		testsMap: testsMap,
	}

	downstreams := asset.GetDownstreams()
	if len(downstreams) != 0 {
		channelAsset.OutPutChannels = make(map[string]chan *TransitionTask, len(downstreams))
		for _, downstreamName := range asset.GetDownstreams() {
			channelAsset.OutPutChannels[downstreamName] = make(chan *TransitionTask, config.Cores)
		}
	}
	upstreams := asset.GetUpstreams()
	if len(upstreams) == 0 {
		channelAsset.InputChannels = map[string]chan *TransitionTask{
			"start": make(chan *TransitionTask, config.Cores),
		}
	} else {
		channelAsset.InputChannels = make(map[string]chan *TransitionTask, len(upstreams))
		for _, upstreamName := range asset.GetUpstreams() {
			channelAsset.InputChannels[upstreamName] = channelAssets[upstreamName].OutPutChannels[channelAsset.Name]
		}
	}
	return &channelAsset
}

func (dag *ChannelDag) Push(taskId string, data interface{}, resultChan chan map[string]interface{}) chan map[string]interface{} {
	return dag.PushContext(context.Background(), taskId, data, resultChan)
}

// PushContext starts a DAG run as a child of ctx (when ctx carries an active
// OpenTelemetry span, the DAG span attaches to it; otherwise a new root trace
// is started).
func (dag *ChannelDag) PushContext(ctx context.Context, taskId string, data interface{}, resultChan chan map[string]interface{}) chan map[string]interface{} {
	if ctx == nil {
		ctx = context.Background()
	}
	taskUUID := uuid.New().String()

	runCtx, runSpan := tracing.Tracer().Start(
		ctx,
		"teal.dag "+dag.DagInstanceName,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("teal.dag.name", dag.DagInstanceName),
			attribute.String("teal.dag.uuid", dag.DagInstanceUUID),
			attribute.String("teal.dag.mode", "channel"),
			attribute.String("teal.task.id", taskId),
			attribute.String("teal.task.uuid", taskUUID),
			attribute.Int("teal.dag.assets_count", len(dag.assetsMap)),
		),
	)

	if dag.numberOfFinalTasks == 0 || len(dag.dagGrpah) == 0 {
		runSpan.End()
		if resultChan != nil {
			resultChan <- map[string]interface{}{}
		}
		return resultChan
	}

	tr := &taskResult{
		results:              make(map[string]interface{}),
		remainingTasksNumber: new(atomic.Int32),
		resultChan:           resultChan,
		ctx:                  runCtx,
		span:                 runSpan,
	}
	tr.remainingTasksNumber.Store(int32(dag.numberOfFinalTasks))
	dag.mu.Lock()
	dag.completeTasksResults[taskId] = tr
	dag.mu.Unlock()

	log.Debug().Str("DAG", dag.DagInstanceName).Str("taskId", taskId).Str("taskUUID", taskUUID).Int("results", dag.numberOfFinalTasks).Msg("New task has been registred")
	for _, assetName := range dag.dagGrpah[0] {
		routine := dag.dagRoutineMap[assetName]
		dag.propagateTask(runCtx, taskId, taskUUID, "", false, false, routine.InputChannels, data)
	}
	return resultChan
}

func (dag *ChannelDag) markTaskError(taskId string) {
	dag.mu.RLock()
	tr, ok := dag.completeTasksResults[taskId]
	dag.mu.RUnlock()
	if ok && tr != nil {
		tr.hasErrors.Store(true)
	}
}

func (dag *ChannelDag) Stop() {
	log.Debug().Str("DAG", dag.DagInstanceName).Str("taskId", STOP_TASK_ID).Int("results", dag.numberOfFinalTasks).Msg("Stop task has been registred")

	for _, assetName := range dag.dagGrpah[0] {
		routine := dag.dagRoutineMap[assetName]
		dag.propagateTask(context.Background(), STOP_TASK_ID, "", "", true, false, routine.InputChannels, nil)
	}
}

func (routine *DagRoutine) run(wg *sync.WaitGroup) {
	log.Info().
		Str("DAG", routine.dag.DagInstanceName).
		Str("assetName", routine.Name).
		Msg("Starting routine")

	defer wg.Done()
	for {
		params := make(map[string]interface{}, len(routine.InputChannels))
		var ignore bool
		var taskId string
		var taskUUID string
		var taskCtx context.Context
		for channelName, inputChannel := range routine.InputChannels {
			inputTask := <-inputChannel
			log.Debug().
				Str("DAG", routine.dag.DagInstanceName).
				Str("channelName", channelName).
				Str("assetName", routine.Name).
				Str("taskId", inputTask.TaskID).Msg("task received")
			if inputTask.StopSignal {
				routine.dag.propagateTask(context.Background(), inputTask.TaskID, inputTask.TaskUUID, routine.Name, true, true, routine.OutPutChannels, nil)
				log.Debug().
					Str("DAG", routine.dag.DagInstanceName).
					Str("channelName", channelName).
					Str("taskId", inputTask.TaskID).
					Str("assetName", routine.Name).Msg("Stop signal received")
				return
			}
			if inputTask.IngoreSignal {
				ignore = true
			}
			params[channelName] = inputTask.Data
			taskId = inputTask.TaskID
			taskUUID = inputTask.TaskUUID
			if taskCtx == nil && inputTask.Ctx != nil {
				taskCtx = inputTask.Ctx
			}
		}
		if taskCtx == nil {
			taskCtx = context.Background()
		}

		if !ignore {
			log.Debug().
				Str("DAG", routine.dag.DagInstanceName).
				Str("assetName", routine.Name).
				Str("taskId", taskId).
				Msg("Executing asset...")
			startTaskTs := time.Now().UnixMilli()
			assetCtx, assetSpan := tracing.Tracer().Start(
				taskCtx,
				"teal.asset "+routine.Name,
				trace.WithSpanKind(trace.SpanKindInternal),
				trace.WithAttributes(
					attribute.String("teal.dag.name", routine.dag.DagInstanceName),
					attribute.String("teal.task.id", taskId),
					attribute.String("teal.task.uuid", taskUUID),
					attribute.String("teal.asset.name", routine.Name),
				),
			)
			// Create TaskContext
			ctx := &processing.TaskContext{
				TaskID:       taskId,
				TaskUUID:     taskUUID,
				InstanceName: routine.dag.DagInstanceName,
				InstanceUUID: routine.dag.DagInstanceUUID,
				Input:        params,
				Ctx:          assetCtx,
			}
			outputData, err := routine.Asset.Execute(ctx)
			stopTaskTs := time.Now().UnixMilli()
			if err != nil {
				assetSpan.RecordError(err)
				assetSpan.SetStatus(codes.Error, err.Error())
				assetSpan.End()
				routine.dag.markTaskError(taskId)
				log.Error().Caller().Stack().
					Str("DAG", routine.dag.DagInstanceName).
					Str("assetName", routine.Name).
					Str("taskId", taskId).
					Float64("durationSec", float64(stopTaskTs-startTaskTs)/1000.0).
					Err(err).
					Msg("Asset Error")
				routine.dag.propagateTask(taskCtx, taskId, taskUUID, routine.Name, false, true, routine.OutPutChannels, nil)
			} else {
				if outputData != nil {
					log.Debug().
						Str("DAG", routine.dag.DagInstanceName).
						Str("assetName", routine.Name).
						Str("taskId", taskId).
						Msgf("Complete with data: %v", outputData)
				}
				testResults := routine.Asset.RunTests(ctx, routine.testsMap)

				// Log test results if any tests were run
				if len(testResults) > 0 {
					passed := 0
					failed := 0
					for _, result := range testResults {
						switch result.Status {
						case processing.TestStatusSuccess:
							passed++
						case processing.TestStatusFailed:
							failed++
						}
					}
					assetSpan.SetAttributes(
						attribute.Int("teal.asset.tests_total", len(testResults)),
						attribute.Int("teal.asset.tests_passed", passed),
						attribute.Int("teal.asset.tests_failed", failed),
					)
					log.Info().
						Str("DAG", routine.dag.DagInstanceName).
						Str("assetName", routine.Name).
						Str("taskId", taskId).
						Int("totalTests", len(testResults)).
						Int("passed", passed).
						Int("failed", failed).
						Msg("Tests executed")
				}
				assetSpan.End()

				stopTaskTs := time.Now().UnixMilli()
				log.Info().
					Str("DAG", routine.dag.DagInstanceName).
					Str("assetName", routine.Name).
					Str("taskId", taskId).
					Float64("durationSec", float64(stopTaskTs-startTaskTs)/1000.0).
					Msg("Asset complete")
				routine.dag.propagateTask(taskCtx, taskId, taskUUID, routine.Name, false, false, routine.OutPutChannels, outputData)
			}
		} else {
			_, skippedSpan := tracing.Tracer().Start(
				taskCtx,
				"teal.asset "+routine.Name,
				trace.WithSpanKind(trace.SpanKindInternal),
				trace.WithAttributes(
					attribute.String("teal.dag.name", routine.dag.DagInstanceName),
					attribute.String("teal.task.id", taskId),
					attribute.String("teal.task.uuid", taskUUID),
					attribute.String("teal.asset.name", routine.Name),
					attribute.Bool("teal.asset.skipped", true),
				),
			)
			skippedSpan.End()
			log.Warn().
				Str("DAG", routine.dag.DagInstanceName).
				Str("assetName", routine.Name).
				Str("taskId", taskId).
				Msg("Task has been ingored")
			routine.dag.propagateTask(taskCtx, taskId, taskUUID, routine.Name, false, true, routine.OutPutChannels, nil)
		}
	}

}

func (dag *ChannelDag) propagateTask(taskCtx context.Context, taskId string, taskUUID string, assetName string, stop bool, ingore bool, channels map[string]chan *TransitionTask, data interface{}) {

	if channels == nil {
		log.Debug().
			Str("DAG", dag.DagInstanceName).
			Str("assetName", assetName).
			Str("taskId", taskId).
			Msg("No next channels found")

		if taskId != STOP_TASK_ID {
			dag.mu.Lock()
			resultTask, ok := dag.completeTasksResults[taskId]
			if !ok {
				dag.mu.Unlock()
				return
			}
			resultTask.results[assetName] = data
			dag.mu.Unlock()

			// Decrement after the map write so the goroutine that observes
			// remaining==0 is guaranteed to see all other goroutines' writes
			// (Mutex release happens-before the subsequent atomic Add; the
			// goroutine that sees zero load happens-after every Add).
			if resultTask.remainingTasksNumber.Add(-1) == 0 {
				log.Debug().
					Str("DAG", dag.DagInstanceName).
					Str("assetName", assetName).
					Str("taskId", taskId).
					Str("taskUUID", taskUUID).
					Msg("Task complete")

				runCtx := resultTask.ctx
				if runCtx == nil {
					runCtx = context.Background()
				}

				// Execute root tests after all DAG tasks are complete
				if dag.testsMap != nil {
					log.Info().Str("taskId", taskId).Str("taskUUID", taskUUID).Msg("Executing root tests")
					for testName, testCase := range dag.testsMap {
						// Only run tests with "root." prefix
						if len(testName) >= 5 && testName[:5] == "root." {
							testCtx, testSpan := tracing.Tracer().Start(
								runCtx,
								"teal.test "+testName,
								trace.WithSpanKind(trace.SpanKindInternal),
								trace.WithAttributes(
									attribute.String("teal.dag.name", dag.DagInstanceName),
									attribute.String("teal.task.id", taskId),
									attribute.String("teal.task.uuid", taskUUID),
									attribute.String("teal.test.name", testName),
									attribute.String("teal.test.scope", "root"),
								),
							)
							rootCtx := &processing.TaskContext{
								TaskID:       taskId,
								TaskUUID:     taskUUID,
								InstanceName: dag.DagInstanceName,
								InstanceUUID: dag.DagInstanceUUID,
								Ctx:          testCtx,
							}
							status, executedTestName, err := testCase.Execute(rootCtx)
							if status {
								testSpan.SetAttributes(attribute.String("teal.test.status", string(processing.TestStatusSuccess)))
								log.Info().Str("taskId", taskId).Str("taskUUID", taskUUID).Str("testName", executedTestName).Msg("Root test passed")
							} else {
								testSpan.SetAttributes(attribute.String("teal.test.status", string(processing.TestStatusFailed)))
								if err != nil {
									testSpan.RecordError(err)
									testSpan.SetStatus(codes.Error, err.Error())
								} else {
									testSpan.SetStatus(codes.Error, "root test failed")
								}
								log.Error().Str("taskId", taskId).Str("taskUUID", taskUUID).Str("testName", executedTestName).Err(err).Msg("Root test failed")
							}
							testSpan.End()
						}
					}
				}

				if resultTask.span != nil {
					if resultTask.hasErrors.Load() {
						resultTask.span.SetStatus(codes.Error, "one or more assets failed")
					}
					resultTask.span.End()
				}

				if resultTask.resultChan != nil {
					resultTask.resultChan <- resultTask.results
				}

				dag.mu.Lock()
				delete(dag.completeTasksResults, taskId)
				dag.mu.Unlock()
			}
		}
		return
	}

	for _, output := range channels {
		output <- &TransitionTask{
			TaskID:       taskId,
			TaskUUID:     taskUUID,
			StopSignal:   stop,
			IngoreSignal: ingore,
			Data:         data,
			Ctx:          taskCtx,
		}
		if stop {
			close(output)
		}
	}
}
