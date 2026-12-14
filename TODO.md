# TODO

* [ ] Add a read image MCP tool.
  * It returns an image artifact's HEAD version as an MCP `image` content part.
* [ ] Reorganize background work into a Work Scheduler and a Work Runner.
  * Replace the `maintainer` entry point with `worker`. See
    [Background work reorganization](#background-work-reorganization).
* [ ] Upgrade to partitioned Task engine.
  * Move `tasking` from `v0.2.0-rc1` to `v0.3.0`, together with the reorganization. See
    [Upgrade to partitioned Task engine](#upgrade-to-partitioned-task-engine).

## Background work reorganization

Today `tasking` is built into the `maintenance` package (`maintenance/runner.go`), because
maintenance is the only background work cairn runs. cairn will run more kinds of background work
on `tasking`. After this change, a maintenance sweep is one task type among several.

### The blocks

| Block | What it does | Runs in |
| --- | --- | --- |
| **Cairn API** | Serves the REST API and the MCP endpoint. Runs the business logic. Later, it submits background work too. | `cairn server` |
| **Cairn Work Scheduler** | Runs the `tasking` scheduler partitions this instance owns. Later, the workflow scheduler too. | `cairn worker`, with `schedulers.enable` |
| **Cairn Periodic Trigger** | Runs the timers that submit periodic work, and the timer that cleans up finished tasks. | `cairn worker`, with `timers.enable` |
| **Cairn Work Runner** | Runs the `tasking` receiver and executors: the business logic of each task type this worker supports. Later, workflow steps too. | `cairn worker`, with `tasks.enable` |

A worker runs any mix of the three.

### Entry points

* `server` / `svr`: takes `--sql-pw`, `--s3-access-key` and `--s3-secret-key`, which move off the
  global flag list. Nothing else changes.
* `maintainer` / `mtn`: removed.
* `worker`: new. Its work config file decides which blocks it runs.

Worker flags. The names are a proposal.

| Flag | Env | What it is |
| --- | --- | --- |
| `-c`, `--config-file` | `CAIRN_CONFIG_FILE` | The common cairn config, as today. It now also holds the queue settings. |
| `-w`, `--work-config-file` | `CAIRN_WORK_CONFIG_FILE` | The work config file, below. |
| `--tasking-sql-pw` | `CAIRN_TASKING_SQL_PASSWORD` | The Task Engine DB password. Moves here from `maintainer`. The server needs it too once the API submits work. |
| `--sql-pw` | `CAIRN_APP_SQL_PASSWORD` | cairn's DB password. Moves here from the global flags. Needed only when the runner supports `maintenance`. |
| `--s3-access-key` | `CAIRN_S3_ACCESS_KEY` | The object store access key. Moves here from the global flags. Needed only when the runner supports `maintenance`. |
| `--s3-secret-key` | `CAIRN_S3_SECRET_KEY` | The object store secret key. Moves here from the global flags. Needed only when the runner supports `maintenance`. |
| `--scheduler-instance` | `CAIRN_SCHEDULER_INSTANCE` | This instance's index `i`, in `[0, M)`. Every engine scheduler in this worker uses it. |
| `--scheduler-instances` | `CAIRN_SCHEDULER_INSTANCES` | M, how many scheduler instances share the partitions. Every engine scheduler uses the same M. |
| `--worker-name` | `CAIRN_WORKER_NAME` | The receiver's name. Required when the Work Runner is on. |

`--worker-name` replaces `tasking.workerName`, and keeps its rule: unique per worker, and stable
across that worker's restarts. A receiver reclaims the executions its name held before a restart.
It is a flag, not a config key, because one work config file can serve many workers. It is not
derived from the hostname: a Docker container's hostname changes when it is re-created, which
strands what the old name held.

The maintenance operator uses cairn's DB and the object store, so a worker needs `--sql-pw`,
`--s3-access-key` and `--s3-secret-key` only when its runner supports `maintenance`. Whether it
does depends on the work config, so urfave/cli can't mark these flags `Required`. The worker
checks them after it loads the work config.

### Queue settings, in the common cairn config

The Cairn API will submit background work too. See [The API submits work](#the-api-submits-work).
So the queue settings live in the common cairn config, which every process reads. They stay under
its `tasking:` key. The key names are a proposal.

```yaml
tasking:
  queues: # every process reads this. It must be the same everywhere.
    scheduler:
      task: # the Task Engine scheduler. A `workflow` entry may follow.
        name: cairn-task-engine-scheduler-queue
        totalPartitions: 8 # N
    runner: # one Task Engine work queue per task type, and the type's retry policy
      maintenance:
        name: cairn-maintenance-tasks
        retry:
          initDelaySec: 1
          maxRetries: 0 # a failed sweep is not retried; the next period runs a fresh one
          # maxDelaySec: optional
```

* **Every sender needs N.** The receiver sends its reports to partition queues
  (`TaskReceiverConfig.TotalPartitions` is required). The timers' task client sends to them, and
  later the API's task client will too. A runner-only worker has `schedulers.enable: false` but
  still needs N.
* **One copy for every process.** Every worker and every API server must use the same queues and
  the same N. With one shared file, that is the default.
* **N is checked** whenever the common config loads. It must be a power of two in `[1, 4096]`.
  cairn's validator does not know `tasking`'s `partition_count` tag, so use
  `taskingModel.IsValidPartitionCount`.
* **Each type's retry policy sits next to its queue.** `work.DefineSchedulerTaskQueues` builds the
  scheduler's queue list from this block alone. That list is only for building the scheduler.

### The work config file

It holds only this worker's execution profile: which blocks it runs, and how.

```yaml
schedulers: # the Cairn Work Scheduler
  enable: true
  maintenanceIntSec: 30 # tasking's own backstop sweep, run by each partition
  cancellationGraceIntSec: 60

timers: # the Cairn Periodic Trigger
  enable: true
  taskCleanupIntSec: 300 # how often finished tasks are cleaned up
  taskAgeOutSec: 86400 # how long finished tasks of every type are kept
  active: # periodic work. Each active timer runs on exactly one worker.
    - type: maintenance
      periodIntSec: 60

tasks: # the Cairn Work Runner
  enable: true
  supported:
    - type: maintenance
      workers: 1
```

Why it looks this way:

* **`maintenanceIntSec` and `cancellationGraceIntSec`** come from today's `tasking:` block. Only
  schedulers use them, so they move here. `tasking` requires both, at 10s or more.
* **`timers` is its own block.** The timers only send to the scheduler queues in Redis, so they
  don't need a scheduler in the same worker. A worker can run only the timers.
* **One age out for every type.** `timers.taskAgeOutSec` comes from today's
  `maintenance.taskAgeOutSec`. One cleanup timer, every `taskCleanupIntSec`, deletes the old
  finished tasks of every type. Today's maintenance trigger cleans up after each sweep instead.
* **The task type is the key** that ties the two files together: `tasking.queues.runner.<type>` in
  the common config, and `timers.active[].type` and `tasks.supported[].type` here.

Checks when a worker starts:

* At least one of `schedulers.enable`, `timers.enable` and `tasks.enable` is on.
* No type is listed twice in `timers.active`, or twice in `tasks.supported`.
* Every type named in either file is a known task type. Every type in the work config has a queue
  in `tasking.queues.runner`. The validator's `task_type` tag checks this.
* With the scheduler on: `0 <= i < M`, and `M <= N` for every engine's N. An instance past N owns
  no partition of that engine. `work.NewScheduler` checks this.
* With the runner on: `--worker-name` is set.
* With the runner supporting `maintenance`: `--sql-pw`, `--s3-access-key` and `--s3-secret-key`
  are set.

Read the file with its own `viper.New()`. The common config uses viper's global instance, and the
two must not mix.

### Changes to the common cairn config

`TaskEngineConfig` keeps its `tasking:` key but now holds only `queues`. The rest moves to a flag
or to the work config. The defaults in `InstallDefaultServerConfigValues` follow, with a default N
of 8.

| Today | After |
| --- | --- |
| `tasking.workerName` | `--worker-name` flag |
| `tasking.schedulerQueue` | `tasking.queues.scheduler.task.name` |
| (new) | `tasking.queues.scheduler.task.totalPartitions` |
| `tasking.taskQueue` | `tasking.queues.runner.maintenance.name` |
| (new) | `tasking.queues.runner.<type>.retry`. Today's `maintenanceTaskRetry` is the default for `maintenance`. |
| `tasking.schedulerMaintenanceIntSec` | work config `schedulers.maintenanceIntSec` |
| `tasking.cancellationGraceIntSecs` | work config `schedulers.cancellationGraceIntSec` |
| `maintenance.sweepIntSec` | work config `timers.active[].periodIntSec`, on the `maintenance` entry |
| `maintenance.taskAgeOutSec` | work config `timers.taskAgeOutSec` |
| `maintenance.objAgeOutSec`, `maintenance.unreferencedObjAgeOutSec` | Stay. The maintenance manager reads them. |
| `persistence.sql.tasking`, `persistence.redis` | Stay. They are connection settings. |

### Task types

A task type is one kind of background work. Each is defined once in code, and both blocks read the
same definition. A definition holds:

* the type key, such as `maintenance`
* the `tasking` task name. For maintenance, `perform-maintenance`.
* the receiver buffer length. For maintenance, 2.
* how to build its processor from cairn's parts, as a `ProcessorBuilder`. For maintenance, the
  operator itself: `maintenance.Operator` implements `tasking`'s `TaskExecutionProcessor`, and
  `work.BuildMaintenanceOperator` builds it.
* for a timer-driven type, how its timer submits one task through the `Client`. The timer sets
  the deadline (1.5 periods). The client records the `source` in the metadata.

The task name, the buffer length, the timer submit and the processor builder are the `taskTypes`
table in `work/tasks.go`.

The retry policy is not part of the code definition. It is in the common config, under
`tasking.queues.runner.<type>.retry`. Today's `maintenanceTaskRetry` becomes its default.

### Every scheduler routes every task type

A scheduler sends a task to the queue configured for its task name. So every scheduler's
`TaskQueues` lists every type in `tasking.queues.runner`, whatever this worker's runner supports.
A type left out is never dispatched. This is also why the queue settings must match everywhere.

`tasking` requires a `Processor` on every task definition, in the scheduler and client configs too
(`TaskDefinition.Processor` is `validate:"required"`), and `Workers` and `BufferRequests` of 1 or
more. A scheduler-only worker should not build the maintenance operator just to fill that field: it
needs cairn's DB, the object store and Docker. So the scheduler side uses a stub processor that
never runs, and fails loudly if it does. A later `tasking` release could require `Processor` only
in the receiver config.

### The API submits work

DESIGN §7.1 plans a "Reap unassociated objects" endpoint that launches a task. More will follow.

* The queue settings are in the common config, so the server already has them.
* The server builds its client with `work.NewClient`, the same code the timers use. A client
  needs the scheduler queue and N, and reads each type's retry policy from the runner queues. It
  does not need M or the instance index, and its `tasking` client gets no `TaskQueues`.
* The server then also needs the Task Engine DB and Redis. `--tasking-sql-pw` is added to
  `server` too.
* None of this is built until the first endpoint needs it. This change only puts the config where
  the API can read it.

### Package layout (proposal)

* New package `work`. All `tasking` constructors are called from here, as `maintenance/runner.go`
  does today.
  * `tasks.go`: the task type definitions (the `taskTypes` table), the stub processor, and the
    two queue list builders. `DefineSchedulerTaskQueues` builds the scheduler's list from the
    common config. It is only for building the scheduler. `DefineRunnerTaskQueues` builds the
    runner's list from the common config and the work config's `tasks` block. It gets each
    processor from a `TaskProcessorFactory`, which it calls only for a type the runner supports.
  * `persistence.go`: `NewTaskEnginePersistence`, copied from `maintenance/runner.go`. The
    `maintenance` copy goes away with that file.
  * `maintenance.go`: `BuildMaintenanceOperator`, which builds the maintenance operator and its
    parts: cairn's DB, the object store and the volume manager. It has its own copies of the
    builders in `app/common.go`. It starts the volume manager, and returns a cleanup for it with
    the operator.
  * `client.go`: the `Client`, the one way cairn submits work to the Task Engine. It has
    `RequestMaintenance` and `CleanupTerminalTasks`, built from today's `Trigger`. The caller
    passes the deadline. Cleanup takes a list of task types; an empty list means every type. The
    timers share one client. Later, the API server builds its own, and user-launched tasks go
    through it.
  * `scheduler.go`: the `Scheduler`. It holds the engine schedulers: the Task Engine scheduler
    group, and later the workflow scheduler. It has only `Start` and `Stop`. The caller hands it
    the Task Engine work queue list.
  * `trigger.go`: the `PeriodicTrigger`, separate from the `Scheduler`. It has only `Start` and
    `Stop`. It runs one timer per entry in `timers.active`. Each tick submits one task of the type
    through the client, with 1.5 periods as the deadline. It also runs one cleanup timer, every
    `taskCleanupIntSec`. Each tick calls `CleanupTerminalTasks` for every type, with
    `taskAgeOutSec`. The caller hands it the client.
  * `runner.go`: the Work Runner. It holds the `tasking` receiver, and has only `Start` and `Stop`.
    `Start` runs the receiver's `Initialize`, then its `Start`, and stops the receiver if either
    fails. The caller hands it the work queue list, with a real processor for each supported type.
    `DefineRunnerTaskQueues` builds that list. `NewRunner` refuses the scheduler's list.
  * `operator.go`: the `Operator`, which runs one worker instance. It has only `Start` and `Stop`.
    `NewOperator` checks the work config, then builds the Task Engine DB client and the Redis
    client, then the parts the work config turns on: the client and the `PeriodicTrigger`, then
    the `Scheduler`, then the processors and the `Runner`. The runner comes last, because its
    processors connect to cairn's DB and Docker, and its receiver starts goroutines. The Operator
    keeps each processor's cleanup. Start and Stop follow
    [Lifecycle inside one worker](#lifecycle-inside-one-worker).
  * The factory seams move here: `TaskReceiverFactory`, `TaskSchedulerFactory` (now with
    `instanceIndex`), `TaskClientFactory`, `IntervalTimerFactory`, and their compile-time checks.
    The Operator's own seams are in `OperatorFactories`.
* `models/work_config.go`: the work config model, the task type ENUM, its defaults and
  `Validate`. Reading the file goes in `main.go`, next to `loadApplicationConfig`.
* `models/config.go`: `TaskEngineConfig` holds the queue settings. `ObjectStoreConfig.Creds`
  stops being `validate:"required"`. Today a worker without S3 keys would fail config validation,
  though it never opens the object store. The S3 keys are checked where the object store is built
  instead. cairn's DB password has no such problem: it is `validate:"-"`.
* `maintenance`: keeps the business logic, `Manager` and `Operator`. `runner.go` goes away.
  `Operator` implements `tasking`'s `TaskExecutionProcessor`, so the receiver runs it directly.
  `maintenance` keeps its import of `tasking`'s models.
* `app/worker.go` replaces `app/maintenance.go`. It is a thin adapter around `work.Operator`. In
  its `Start(ctx, fatalErrors)` it builds the Operator, with an `OnFatal` that posts to
  `fatalErrors` without blocking, then starts it. Its `Stop` stops the Operator.
* `main.go`: `worker` replaces `maintainer`, and `runWorker` replaces `runMaintainer`. The fatal
  error channel stays at 2: the scheduler group and the receiver each report at most once.
  `--sql-pw`, `--s3-access-key` and `--s3-secret-key` move off the global flag list onto `server`
  and `worker`. `loadApplicationConfig` takes them as optional arguments, as it already takes
  `taskingSQLPassword`.
* `test/interfaces.go`: `DefineTaskScheduler` gains `instanceIndex`. Regenerate the mocks with
  `make mock`.
* `maintenance/runner_test.go` splits into `work/*_test.go`.

### Lifecycle inside one worker

`work.Operator` runs it.

* Start: the Work Runner (receiver `Initialize`, then `Start`), then the scheduler group, then the
  Periodic Trigger. The runner goes first so crash recovery finishes before new work arrives. The
  timers go last so the first submission has a scheduler to reach, when this worker runs one.
* Stop: the reverse. Periodic Trigger, scheduler, runner, then the processors' cleanups. A failed
  Start stops whatever already started, and runs the cleanups. A failed build runs the cleanups of
  the processors already built.
* Across workers, start order is not controlled, and need not be. Messages wait in their Redis
  queues.

### Deployment rules

* `tasking.queues` in the common config, including N, is the same on every worker and every API
  server.
* Every scheduler uses the same M, and each index from 0 to M-1 runs exactly once. When M changes,
  stop every scheduler before any starts again. A rolling restart is not safe. See `tasking`'s
  `task/DESIGN.md` §14.7.
* Changing N means stopping everything and letting the old partition queues drain (§14.8).
* Each partition is one goroutine, one Redis reader and one sweep every `maintenanceIntSec`.
* Each active timer runs on exactly one worker. This is the deployer's job: cairn does not check
  it. Two would submit each period's task twice. For maintenance that is safe, since a sweep is
  level-triggered, but wasteful.
* Every Periodic Trigger runs the cleanup timer, so two workers with `timers.enable` both clean
  up. That is safe: both delete the same tasks. One may log a failed delete for a task the other
  already removed.
* Runners can scale out. `workers` counts per worker, so two runners that support `maintenance`
  can run two sweeps at once. That is safe for the same reason, and also wasteful.

### Later: the workflow engine

* `tasking.queues.scheduler.workflow`, with its own `name` and `totalPartitions`. The workflow
  engine has its own N.
* The workflow scheduler shares M and the instance index with the Task Engine scheduler. One
  `--scheduler-instance` and `--scheduler-instances` pair serves every engine scheduler. The
  `M <= N` check then covers the workflow engine's N too.
* The Work Scheduler also runs the workflow scheduler, and a `notify` producer with `EmitCreator`
  set. Without it, every step sits in RUNNING until its deadline.
* The Work Runner also hosts the step queue from `tasking.DefineTaskQueueForWorkflowStep`.

### Docs and files to update

* `README.md`: the "Two processes" table (`cairn maintainer` becomes `cairn worker` and its
  blocks); "Only the `maintainer` reads Redis"; the `tasking:` config example (now only
  `queues`); the flags table (`--tasking-sql-pw` is "maintainer only"; it becomes worker, and
  later server. `--sql-pw` and the `--s3-*` flags are no longer global); the `make mtn` target.
* `DESIGN.md` §8.3 ("cairn embeds client + scheduler + a receiver") and §9.
* `demo/server_config.yml`: reshape the `tasking:` block to hold only `queues`, and drop the moved
  `maintenance` keys. Add a demo work config file next to it.
* `Makefile`: `mtn` becomes a `worker` target that passes both files.
* `main.go`: the `runMaintainer` doc and the `maintainer` description say the daemon must be a
  single instance. Now only each timer, and each scheduler index, must run once.

## Upgrade to partitioned Task engine

`tasking` v0.3.0 splits each scheduler into N **partitions**. Each partition has its own queue,
`<schedulerQueue>-p<n>`, its own sweep, and its own goroutine. M scheduler **instances** share the
partitions: instance `i` runs every partition `p` where `p % M == i`. See `tasking`'s
`task/DESIGN.md` §14 and `task/README.md`.

### Dependency

* Bump `github.com/alwitt/tasking` to `v0.3.0` in `go.mod`.
* `goutils` stays at `v0.12.5`. `tasking` v0.3.0 needs the same version, so no `goutils` bump
  comes with this.
* The jump also brings in the BSP engine. cairn does not use it, but its tables come with the
  migrations.

### Code

Most of the code work is in [Background work reorganization](#background-work-reorganization).
What the upgrade itself needs:

* `tasking.NewTaskScheduler` takes `instanceIndex` after the config. `TaskSchedulerFactory` and
  `DefineTaskScheduler` in `test/interfaces.go` follow it.
* Set `TotalPartitions` (N) on the receiver, scheduler and client configs, and `TotalInstances`
  (M) on the scheduler config. Without N, each `tasking` constructor rejects its config.
* Tests: rejection cases for N (unset, not a power of two, above 4096) and for the index
  (negative, M or more). A wiring check that the same N reaches the receiver, the scheduler and
  the client.

### Database (Task Engine schema)

* v0.3.0 adds a NOT NULL `slot` column to `tasks` and `task_executions`, and to the workflow and
  BSP tables. It comes in two migrations:
  * `20261202010359` adds `slot` as nullable.
  * `20261202023206` makes it NOT NULL and adds the `(state, slot)` indexes.
* Old rows have no slot. The slot is a Go hash of the row ID, so SQL can't fill it in.
  `tasking`'s `utils/back-fill-slot` does, run between the two migrations with everything
  stopped.
* cairn applies this schema with the `alwitt/tasking-migration` image. The `Makefile` pins
  `0.2.0-rc1`. There is no `0.3.0` image locally yet. Build and push it from `tasking`'s
  `docker/Dockerfile.migration` first.
* The dev stack is wiped, not backfilled. Its Task Engine database only holds maintenance task
  history. So in the `Makefile`, only the image tag in `dev-tasking-migrate` changes, to `0.3.0`.
  It needs no `--to-version` option and no backfill target.
* Neither Postgres container in `docker/docker-compose.yml` has a named volume, so `make down`
  then `make up` starts both databases empty. Then run `make dev-migrate` and
  `make dev-tasking-migrate`. The RustFS volumes are named and survive this.
* cairn's own schema does not change. No cairn migration is needed.

### Rollout for an existing deployment

1. Stop the maintainer. Today it is the only process that uses the Task Engine.
2. Apply the `tasking` migrations up to `20261202010359`.
3. Run the slot backfill.
4. Apply the rest of the migrations.
5. Start the new workers.

Old Redis keys: the old scheduler queue (`<schedulerQueue>` with no `-p<n>`) and its buffer are no
longer read. Nor is the old task queue, if its name changes. Any message left in them is lost.
That is safe. Messages are only pokes, the database is the source of truth, and the sweep re-sends
a lost dispatch to the queue now configured. The one message the sweep can't rebuild is a cancel,
and cairn never cancels a task. The stale keys can be deleted or left alone.

Executions the maintainer still held stay claimed by its old `workerName`. Give that name to the
first runner as `--worker-name` so it reclaims them, or let them time out on their deadline.

### Noticed in `tasking` (not cairn work)

* v0.3.0 tracks a 42 MB compiled binary, `utils/back-fill-slot/back-fill-slot`. It ships in the
  module zip every consumer downloads. Remove it and add it to `.gitignore` before the next
  release.
