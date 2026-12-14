# Changelog

## [1.5.0] 2026-12-14

### Added

- **Встроенный драйвер MySQL** (`type: mysql` на базе `github.com/go-sql-driver/mysql v1.11.0`,
  полный паритет с драйвером PostgreSQL):
  - `MySQLDBEngine` ([`pkg/drivers/mysql.go`](pkg/drivers/mysql.go)) с `MultiStatements`,
    пулом подключений (`pool_max_conns`), параметрами `extraParams` и полной поддержкой TLS
    (`db_sslnmode`, `db_root_cert`, `db_cert`, `db_key` и их `*_env`-переменные).
  - Потокобезопасное и межпроцессное создание схем `CreateSchema` через `sync.Mutex` +
    именованный advisory lock `GET_LOCK`/`RELEASE_LOCK`.
  - `ToDataFrame` и батчевый параметризованный `PersistDataFrame` во временную таблицу
    (`pkg/drivers/mysql_dataframe.go`) + `SimpleTest` (`pkg/drivers/mysql_test_cases.go`).
  - Нативный OpenTelemetry-трейсинг (`mysql.query` в `pkg/drivers/mysql_tracer.go`) при
    наличии активного спана в контексте.
  - Иконка MySQL в Debug UI (`teal-ui`, вшита в `internal/domain/services/dist/`).
  - Юнит-тесты и live-интеграционные тесты на MySQL 8.4 (`TEAL_TEST_MYSQL_HOST`).

### Fixed

- Исправлена загрузка `db_sslnmode_env` в `pkg/core/core.go` (ранее значение из env
  записывалось обратно в `DBSSLModeEnv` вместо `DBSSLMode`).

## [1.4.1] 2026-12-07

### Security & Dependencies

- Закрыты уязвимости `govulncheck` (`GO-2026-6974` в `go.opentelemetry.io/otel/trace`,
  `GO-2026-6629` в `golang.org/x/text`) и обновлён отозванный `github.com/gabriel-vasile/mimetype`
  (`v1.4.15` → `v1.4.16`).
- Обновлены зависимости: `go.opentelemetry.io/otel` `v1.43.0` → `v1.48.0`,
  `github.com/jackc/pgx/v5` `v5.10.0` → `v5.13.0`, `github.com/gin-contrib/cors` `v1.7.7` → `v1.7.11`,
  `github.com/quic-go/quic-go` `v0.61.0` → `v0.66.0`, `go.mongodb.org/mongo-driver/v2` `v2.8.0` → `v2.10.1`,
  `golang.org/x/{crypto,net,text,sys,sync}`, `github.com/stretchr/testify` `v1.11.1` → `v1.12.1`.
- Минимальная версия Go и CI/Release workflows подняты до Go `1.26`.

## [1.4.0] 2026-12-07

### Added

- **Нативный OpenTelemetry-трейсинг** (`pkg/tracing`, обратная совместимость 100%, без
  настроенного `TracerProvider` работает как no-op):
  - `ChannelDag.PushContext` и `DebugDag.PushContext` для привязки запуска DAG к родительскому `context.Context` (`Push` делегирует в `PushContext`).
  - `TaskContext.Ctx` и `TaskContext.Context()` для передачи активного спана в SQL-ассеты, тесты и кастомные raw Go-ассеты.
  - Иерархия спанов: `teal.dag <name>` → `teal.asset <assetName>` → `teal.sql.<op>` (`create_table`, `insert`, `truncate_table`, `create_view`, `custom`, `dataframe`, `persist_inputs`) и `teal.test <testName>` (для ассет- и root-тестов).
  - `pgx.QueryTracer` в `PostgresDBEngine.Connect()` (создаёт дочерние спаны `pgx.query`, только если во входящем `ctx` есть активный спан; `pgx.ErrNoRows` не помечается ошибкой).
  - Race-тесты в `pkg/tracing`, `pkg/dags` и `pkg/drivers`.

## [1.3.0] 2026-08-07

### Fixed

- **Гонка при первом параллельном создании схемы стейджа окончательно закрыта**
  ([#008](docs/issues/008-create-schema-race-on-parallel-first-creation.md), повторное
  открытие). `CREATE SCHEMA IF NOT EXISTS` из v1.2.13 оказался недостаточен: PostgreSQL
  проверяет каталог вне блокировки, поэтому две сессии проходят проверку и обе вставляют
  в `pg_namespace` — 23505 на `pg_namespace_nspname_index` продолжал ронять ассет и весь
  его downstream. С переходом на `pgxpool` (v1.2.x, [#001](docs/issues/001-pgx-conn-panic-on-parallel-asset-execution.md))
  окно стало шире: ассеты действительно работают в разных сессиях
  - DDL вынесен в драйвер — новый метод `DBDriver.CreateSchema(tx, schemaName)`
  - PostgreSQL: `sync.Mutex` (горутины одного процесса) + `pg_advisory_xact_lock` по
    имени схемы (разные процессы teal на одной БД); DDL выполняется в savepoint, а
    `42P06`/`23505` трактуются как success, поэтому проигранная гонка больше не аборчит
    транзакцию ассета
  - DuckDB: отдельный `schemaMutex` (не тот, что держит `ConcurrencyLock()`)

### Breaking

- `DBDriver` пополнился методом `CreateSchema` — сторонние реализации драйверов надо
  дописать

### Changed

- Зависимости: `quic-go` 0.59.1 → 0.61.0, `mongo-driver/v2` 2.5.0 → 2.8.0,
  `go-toml/v2` 2.2.4 → 2.4.3, `validator/v10` 10.30.1 → 10.30.3, `protobuf` 1.36.10 →
  1.36.11, `mimetype` 1.4.12 → 1.4.15, `gin-contrib/sse` 1.1.0 → 1.1.1, `go-urn` 1.4.0 →
  1.5.0, `ugorji/go/codec` 1.3.1 → 1.3.2 (дерево gin за тегом `teal_ui` — `go get -u ./...`
  его не видит). Прямые зависимости уже были на последних версиях

## [1.2.20] 2026-07-25

### Fixed

- `StoringConsoleWriter.Write` писал в `consoleWriter` вне блокировки — гонка при
  логировании из горутин ассетов, если writer сконструирован не над `os.Stderr`
  (`bytes.Buffer`, `MultiWriter`, свой sink). Добавлен `writeMu`, сеттеры и чтение `ctx`
  тоже под блокировкой

### Changed

- CI прогоняет тесты под race detector

## [1.2.19] 2026-07-25

### Changed

- CI прогоняет `go test` рядом с `vet` и `build` — до этого сьют вообще не запускался
- `writer_test.go` чинён: тест искал запись по полю `task_name`, тогда как
  `extractTaskName` читает `taskId`; проверки длины подняты до `require`

## [1.2.18] 2026-07-25

### Fixed

- Генерируемая обёртка `COUNT_TEST_SQL_*` использовала два DuckDB-only конструкта и
  падала на PostgreSQL: `having test_count > 0` (PG не резолвит алиас выходной колонки
  в `HAVING`) и подзапрос без алиаса. Теперь `having count(*) > 0` и `) as teal_test_src`
- `PostgresDBEngine.SimpleTest` сравнивал `err == sql.ErrNoRows`, а pgx v5 возвращает
  обёрнутый `pgx.ErrNoRows` — прошедший тест (0 строк) отдавался как ошибка выполнения.
  Заменено на `errors.Is`
- Существующим проектам нужен повторный `teal gen` — старая обёртка вшита в
  `internal/model_tests/*.go`

## [1.2.17] 2026-07-24

### Fixed

- `teal gen` падал с «negative Repeat count» на путях ассетов длиннее 70 символов —
  счётчик точек в статус-строке ограничен `max(0, …)`

## [1.2.16] 2026-07-24

### Fixed

- `teal version` печатал `dev` при установке через `go install …@vX.Y.Z` (ldflags
  проставляются только на релизной сборке). Добавлен `ResolvedVersion()` с откатом на
  версию модуля из `runtime/debug.ReadBuildInfo()`

## [1.2.15] 2026-07-24

### Fixed

- Довершает v1.2.14: в тот тег из-за неудачного `git add` попало только удаление теста,
  а сам `isSingleReadOnlySelect` остался в коде

## [1.2.14] 2026-07-24

### Fixed

- «Run Select» безусловно исполняет отрендеренный SQL модели, «Data Preview» — безусловно
  читает материализованное отношение. Гард `isSingleReadOnlySelect` (из #006) молча
  подменял запрос на `SELECT * FROM <relation>` и ломал превью ещё не материализованных
  или переименованных моделей

## [1.2.13] 2026-07-19

### Fixed

- `CREATE SCHEMA IF NOT EXISTS` в `sql_asset.go` — гонка при первом параллельном создании
  схемы стейджа (#008). Оказалось недостаточным, см. [Unreleased]

## [1.2.12] 2026-07-19

### Breaking

- Опечатка `Rallback` исправлена на `Rollback` в интерфейсе `DBDriver` и обоих драйверах —
  сторонние реализации надо переименовать

## [1.2.11] 2026-07-19

### Added

- Debug UI shows an amber **"0 records"** hint under the asset toolbar when a
  Run Select or Data Preview succeeds but returns an empty result set, instead of
  the green success message

## [1.2.10] 2026-07-19

### Added

- **Data Preview** in the debug UI: reads an asset's materialized relation
  (`SELECT * FROM <name>`) with pagination and shows it in the Data panel — a
  plain "what's in the table" view, independent of the model's transformation SQL
  - New endpoint `POST /api/dag/asset/:name/preview`
  - Magnifying-glass button in the asset toolbar for table/incremental/view assets

## [1.2.9] 2026-07-19

### Added

- Asset action **icon toolbar** under the asset name (Run Select, Run Mutation,
  Truncate, Delete Persisted Data), reachable from any tab
- **Drag-to-pan** on the DAG canvas — hold the mouse button and drag to scroll

### Fixed

- Debug UI bundle was served with a one-year cache; since teal-ui builds fixed
  asset filenames, browsers kept serving a stale dashboard across upgrades. Assets
  are now served with `no-cache`

## [1.2.8] 2026-07-18

### Added

- **Drop / Truncate persisted data** in the debug UI
  - `POST /api/dag/asset/:name/drop` — DROP TABLE (table/incremental) / DROP VIEW (view)
  - `POST /api/dag/asset/:name/truncate` — empty the table (table/incremental)
  - Confirm-dialog buttons in the asset panel

### Fixed

- Data panel now follows the most recent write, so `RUN SELECTED QUERY` results
  are no longer hidden behind a prior mutation's task

## [1.2.7] 2026-07-18

### Fixed

- `teal gen` no longer clobbers an existing `Makefile` in a generated project

## [1.2.6] 2026-07-18

### Fixed

- Correct materialization icons in the dashboard: the gopher marks **raw Go**
  assets only; **custom** materialization gets a table icon and `.sql` extension

## [1.2.5] 2026-07-18

### Changed

- Vendored the teal-ui build that renders result columns in SQL order (UI side of
  the 1.2.2 fix)

## [1.2.4] 2026-07-18

### Fixed

- Asset select previews the materialized relation (`SELECT * FROM <name>`) for
  models whose SQL is not a single read-only SELECT (SCD2 / custom scripts),
  instead of failing or running the model's mutations

## [1.2.3] 2026-07-18

### Fixed

- Postgres `int4` / `int8` columns no longer degrade to null in DataFrames
  (gota only understands `[]int`)

## [1.2.2] 2026-07-18

### Fixed

- Preserve SQL column order in select/test data responses via a `columns` field
  (result rows are maps, so their JSON keys come back alphabetized)

## [1.2.1] 2026-07-18

### Fixed

- `teal ui` passes `-tags teal_ui` when spawning the generated project's UI process

## [1.2.0] 2026-07-18

### Changed

- Updated dependencies to their latest versions (gin, pgx/v5, zerolog, pongo2/v6,
  gin-contrib/cors, and transitive updates)

## [1.1.1] 2026-05-19

### Added

- `pkg/ui` is now gated behind the `teal_ui` build tag, so the default library
  build stays slim; documented the build tag in the README and templates

## [1.1.0] 2026-05-19

### Fixed

- PostgreSQL pipelines now work out of the box (drivers + generation)

## [1.0.2] 2025-11-03

### Added

- **Enhanced CLI Help System**: Comprehensive help output for all commands
  - Added `--help` and `-h` flag support for global and per-command help
  - Documented all commands: `init`, `gen`, `clean`, `ui`, `version`
  - Complete flag documentation with defaults and descriptions
  - Usage examples for each command
  - Detailed command-specific help with `teal [command] --help`

- **Dockerfile Generator**: Automatic multi-stage Dockerfile generation
  - Generated only once (skip if exists) to allow customization
  - Optimized for DuckDB compatibility using Debian bookworm base images
  - CGO-enabled builds for DuckDB native bindings support
  - Security best practices: non-root user with home directory
  - Final image size ~311MB with embedded DuckDB bindings
  - Can be modified for Alpine-based images (~20-30MB) when not using DuckDB

- **Enhanced Clean Command**: New flags for selective file cleanup
  - `--clean-dockerfile` - Delete generated Dockerfile
  - `--clean-main-ui` - Delete UI debug binary main file
  - `--clean-go-mod` - Delete go.mod and go.sum files
  - `--clean-all` - Delete ALL generated files (with confirmation)
  - Smart confirmation logic: specific file flags work independently of model cleaning

### Changed

- **README.md Documentation**: Comprehensive updates and additions
  - Added CLI Commands Reference section with all commands, flags, and examples
  - Added Docker Deployment section explaining Dockerfile design and image characteristics
  - Documented files NOT overwritten by `teal gen` (Dockerfile, go.mod, main files)
  - Updated project structure examples to include Dockerfile
  - Getting Help section showing how to access CLI help
  - Improved discoverability of all CLI features

## [1.0.1] 2025-11-03

### Changed

- **Logging Separation**: Refactored logging approach for better separation of concerns
  - `internal/` packages now use `fmt.Printf` and `panic` instead of zerolog
  - `cmd/teal` uses standard `fmt` output for CLI logging
  - `pkg/` packages continue to use zerolog for library-level structured logging
  - UI assets server (`internal/domain/services/ui_assets_server.go`) now uses simple fmt-based logging
  - Fatal errors in internal packages now use `panic()` instead of `log.Fatal()`
  - Error output uses `fmt.Fprintf(os.Stderr, ...)` for consistency

## [1.0.0] 2025-11-01

### Added

#### UI Dashboard & Development Tools

- **UI Dashboard**: Complete web-based visual interface for monitoring and controlling data pipelines
  - React-based dashboard with embedded assets served by teal CLI binary
  - Static asset server using `//go:embed` for zero-dependency deployment
  - Interactive DAG visualization showing all assets and their dependencies
  - Real-time execution monitoring and task status tracking
  - Test execution results and data quality checks viewer
  - Asset data inspection with pagination support
  - Execution logs viewer for debugging
- **Hot-Reload Development Server**: `teal ui` command with automatic file watching
  - Monitors changes in `assets/`, `profile.yaml`, and `config.yaml`
  - Automatic code regeneration when files change
  - Smart restart: Only API server restarts, UI Dashboard persists
  - Built-in debouncing to prevent excessive regenerations
  - Graceful shutdown with proper signal handling
  - AssetObserver manages lifecycle of both API and UI servers

#### Debug & Monitoring

- **Debug DAG**: Pointer-based architecture with comprehensive monitoring
  - Enhanced task tracking with execution state management
  - Detailed test result tracking per task execution
  - Connection management via REST API (connect/disconnect/status)
  - Asset-level execution and data retrieval
  - Root test execution with detailed result storage
- **REST API Enhancements**:
  - Individual test execution endpoint with data storage (`POST /api/tests/execute/:testName`)
  - Test data retrieval endpoint (`GET /api/tests/data/:testName`)
  - Asset selection/query endpoint (`POST /api/dag/asset/:name/select`)
  - Pagination support for asset data (`offset` and `limit` parameters)
  - README/documentation endpoint (`GET /api/docs/readme`)
  - Connection management endpoints (connect, disconnect, status)
- **Logging Improvements**:
  - Structured SQL execution logging with detailed fields
  - StoringConsoleWriter for capturing logs per task execution
  - Enhanced DuckDB logging optimization
  - Default log level updated to debug for better development experience

#### Template Engine & Code Generation

- **Pongo2 Template Engine**: Migration from Go's `text/template` to pongo2 (v6)
  - Django/Jinja2-compatible template syntax
  - Support for inline `profile.yaml` in SQL files using `{{ define "profile.yaml" }}`
  - Improved whitespace control and template rendering
  - Better control structures and filters
  - Fixed template rendering issues with pointer access
- **Mermaid Diagram Generation**: Migration from PlantUML (`.wsd`) to Mermaid (`.mmd`)
  - Modern, widely-supported diagram format
  - Better integration with documentation tools
  - Proper node ID sanitization for Mermaid compatibility

#### Model & Schema Enhancements

- **Description Fields**: Added optional description field to models and tests
  - Displayed in UI and API responses
  - Improves documentation and understanding of data assets
  - Supports markdown formatting
- **Generated Model Descriptors**: Enhanced with description metadata
- **Airline Example Dataset**: Comprehensive scaffold example with:
  - Multi-stage pipeline (staging → DDS → mart)
  - Fact and dimension tables
  - Test cases demonstrating data quality checks
  - CSV data files for immediate testing

### Fixed

- SIGTERM signal propagation to child process groups during hot-reload
- Child process cleanup before regeneration to prevent port conflicts
- Port release delays ensuring clean restarts
- Pongo2 template rendering with pointer struct field access
- README template whitespace control
- Asset execution interface refactoring
- Generated file cleanup and .gitignore improvements

### Changed

- **Template Syntax**: All templates now use pongo2 (Django/Jinja2 style)
  - `{{ }}` for variables and expressions
  - `{% %}` for control structures
  - Generation-time: `{{ Ref() }}`, `{{ this() }}`
  - Runtime: `{{ TaskID }}`, `{{ ENV() }}`, `{% if IsIncremental() %}`
- **Graph Output**: Changed from `.wsd` (PlantUML) to `.mmd` (Mermaid)
- **Development Workflow**: `teal ui` is now the recommended way to run debug server
- **DAG Execution Stages**: Reordered for better execution flow in scaffold configs
- **Default Log Level**: Changed to `debug` for improved development experience

### Documentation

- Complete UI Dashboard architecture documentation
- Comprehensive hot-reload and development server guide
- Pongo2 template engine usage and examples
- REST API endpoint reference
- AI assistant integration guide (Claude Code, Cursor, Copilot)
- CLAUDE.md with development best practices

## [0.2.0] 2024-12-11

### Added

- PostgreSQL support

## [0.1.10] 2024-12-05

### Added

- Indexes

## [0.1.9] 2024-10-17

### Fixed

- Minor typos
- Docs upadted

## [0.1.8] 2024-10-14

### Fixed

- DuckDB mutex dead lock bugfux

## [0.1.7] 2024-10-12

### Added

- duckdb optimizations

## [0.1.6] 2024-08-26

### Added

- raw go assets
- custom sql assets

### Fixed

- dataframe marshaling

## [0.1.5] 2024-07-30

### Fixed

- teal project generation fails: panic: open ./internal/model_tests/configs.go: no such file or directory

## [0.1.4] 2024-07-28

### Added

- Inline tests (tests after the execution of the model)

### Fixed

- Minor bug fixex

## [0.1.3] 2024-07-19

### Added

- Simple model testing

## [0.1.2] - 2024-07-12

### Added

- Cross database references
- Documentation update

## [0.1.1] - 2024-06-26

### Added

- Initial MVP release!
