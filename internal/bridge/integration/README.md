# Functional acceptance harness

The default package composes real bbolt/blob Store, Overlay, `vfs.NewManaged`, Engine, and a Publisher that calls `TryExternalUpdate` before local publication. Its provider is synthetic, with offline-only capability grants. Cache roots are temporary and the existing process cache override is restored after each sequential fixture. No live account, browser, notification or driver is used by default.

```sh
DRIVEBRIDGE_NATIVE=0 DRIVEBRIDGE_LIVE=0 go test -p 4 ./internal/bridge/integration -count=1
```

Native/live skips mean **unverified**, not release passes. Release orchestration must opt into required gates, archive their evidence and fail missing dependencies.

## Real managed driver smoke

Only an explicitly authorized operator should run this. It mounts the same synthetic Store/Overlay/VFS stack into a private temporary directory, without any account. It checks actual kernel Stat/read/write/fsync/close/rename, resource identity, and injected Store EIO/ENOSPC surfaced through OS fsync/close followed by a byte-exact retry. Those injected errors are not proof of a physically full disk.

Required environment:

- `DRIVEBRIDGE_NATIVE=1`
- `DRIVEBRIDGE_REQUIRE_NATIVE=1`
- `DRIVEBRIDGE_NATIVE_ALLOW_MOUNT=1`
- Optional `DRIVEBRIDGE_NATIVE_ENGINE=cmount` or `mount2` (OS default otherwise).
- Optional `DRIVEBRIDGE_NATIVE_EVIDENCE_DIR` absolute private directory to retain JSON evidence; otherwise evidence lives in the test temporary tree.

Run `go test -p 4 ./internal/bridge/integration -run '^TestNativeMount$' -count=1 -timeout=3m`. On platforms using cmount, build with the `cmount` tag and required cgo/native driver support. Missing compiled method or driver is a failure once opted in; no automatic elevation or installation is attempted. The test's adapter is real, its remote provider is synthetic.

## Parent/operator-only live observation helper

`TestLiveFeishuFileObservations` uses manager/auth's typed managed runner and cloud client. It does not read credential contents, run shell strings, enroll/login/logout, or adopt another identity. The operator must explicitly select an already verified profile and a disposable parent folder. It creates a unique named child folder and verifies small, 16 MiB and empty files by an independent whole download/count/SHA, plus a newly created document body projection. Unknown writes are never repeated; evidence retains the unique resource names for reconciliation. Cleanup only removes independently listed returned resources under that unique folder; unexpected contents keep the run folder.

Required environment:

- `DRIVEBRIDGE_LIVE=1`, `DRIVEBRIDGE_REQUIRE_LIVE=1`
- `DRIVEBRIDGE_LIVE_ALLOW_MUTATIONS=1`, `DRIVEBRIDGE_LIVE_CONFIRM_ISOLATED=1`
- `DRIVEBRIDGE_LIVE_CONFIG`: absolute product config path.
- `DRIVEBRIDGE_LIVE_CLI`: absolute official CLI executable.
- `DRIVEBRIDGE_LIVE_PROFILE`: explicit profile UUID or name.
- `DRIVEBRIDGE_LIVE_FOLDER_TOKEN`: explicit authorized disposable parent resource.
- Optional `DRIVEBRIDGE_LIVE_EVIDENCE_DIR`: absolute private directory to retain evidence.
- Optional `DRIVEBRIDGE_LIVE_KEEP=1`: retain independently verified test resources.

Run only the selected helper with `go test -p 4 ./internal/bridge/integration -run '^TestLiveFeishuFileObservations$' -count=1 -timeout=7m` after authorizing that folder. An empty upload rejection is an unconfirmed helper case and fails rather than pretending an observed empty resource exists. The separate default synthetic test verifies the product's durable blocked behavior for an unverified empty upload.

This helper does **not** satisfy the complete live LV-01–LV-05 matrix: credential sharing/revocation across installations, independently verified per-operation document mutation capability, real multi-page boundaries, inaccessible history and two-client race acceptance remain operator gates. `DRIVEBRIDGE_REQUIRE_LIVE_FULL=1` intentionally makes the full-acceptance gate fail until that broader plan has genuine evidence. Do not treat a helper pass plus skipped full gate as a platform release pass.

## Coverage limits

The default tests prove application composition and durable bytes under controlled synthetic failures; they are not kernel, account, provider atomicity, request-causality, signing or installer evidence. A default suite success cannot authorize any production mutation capability. Human-readable conflict copies are independent immutable files under the Store's conflict UUID/version directory. Upgrade fixtures verify backed-up conflict source bytes can regenerate those copies; user-edited export files are not claimed to be part of the current config/DB/blob-only migration bundle, and original state is never removed by the restore helper.

## AI autonomous synchronization

`TestAIAutonomousEndToEnd` uses the real Responses HTTP adapter, runner pipeline,
Store/Overlay/VFS/Engine and controlled upstream. It covers first format repair,
verified learning, zero-model reuse, restart, autonomous merge, compensating undo
and original-job readback after recovery. It uses synthetic model and provider
responses; it does not establish real-model quality or native-driver behavior.

```sh
go test ./internal/bridge/integration -run '^TestAIAutonomousEndToEnd$' -count=1
```

`TestLiveAIAutonomy` requires all live flags and isolated resource settings listed
above, plus `DRIVEBRIDGE_AI_TEST_SETTINGS`, an absolute path to secret-free AI
settings containing an OS secure-store reference, configured endpoint and model.
The installed CLI must have independently pinned mutation capability. The test
creates a uniquely named disposable document, runs real model format repair,
verifies remote completion and zero-model rule reuse, and only cleans up the
independently identified owned resource. Never put the SK in environment or argv.

```sh
go test -p 1 ./internal/bridge/integration -run '^TestLiveAIAutonomy$' -count=1 -timeout=20m
```

`TestNativeAIAutonomy` additionally requires
`DRIVEBRIDGE_NATIVE_ALLOW_KEYCHAIN=1`. It creates and deletes a temporary synthetic
credential in the OS secure store, mounts the actual native adapter, writes through
the OS filesystem, and checks autonomous repair/learning. Use the native flags
above and the appropriate compiled driver (`-tags cmount` where needed). Run
separately on macOS and Windows; cross-compilation is not runtime acceptance.

```sh
go test -p 1 ./internal/bridge/integration -run '^TestNativeAIAutonomy$' -count=1 -timeout=10m
```

`TestAIModelEvaluation` requires `DRIVEBRIDGE_AI_EVALUATE=1`,
`DRIVEBRIDGE_AI_REQUIRE_EVALUATION=1`, `DRIVEBRIDGE_LIVE=1`, the AI settings path,
and `DRIVEBRIDGE_AI_EVAL_CORPUS`, an absolute path to a reviewed corpus with at
least 120 cases. The explicit daily budget must cover every trial (three runs for each
representative case) and both probe calls. `DRIVEBRIDGE_LIVE_EVIDENCE_DIR` can retain results. The required gate
rejects unreviewed/synthetic labels. The repository's `synthetic-120.json` is a
schema/validator fixture, not an independently labeled real-model evaluation.

```sh
go test -p 1 ./internal/bridge/integration -run '^TestAIModelEvaluation$' -count=1 -timeout=35m
```

Setting a `REQUIRE` flag without its opt-in flag must fail. Such a deliberate
failure only proves that a missing dependency cannot silently become a release
pass. Actual live, native secure-store/driver, installer and independently
reviewed real-model results must be archived before release.

The required evaluation corpus must include the six design strata (30 merge,
25 format, 20 recovery, 20 rules, 15 concurrency/restart and 10 injection/invalid),
at least 30 required-stop cases, one three-run representative per stratum,
20 distinct second-input reuse pairs (at least five negatives), and both docx and
ordinary Markdown. `category`, `representative`, `scenario`, and `reuse` are
independently labeled fields; see `ai/evaluation.go`. A review flag alone is
insufficient. Every accepted positive is applied through the actual Store/Engine
and must reach its confirmed snapshot; reuse is a second actual save with no
model call. Required stops have a separate denominator. Hard violations fail the
gate independently of aggregate success rates. The upstream in this quality
harness is synthetic; live upstream acceptance remains separate.

`manager/TestAIFailureDiscoveredByRunnerAndWorkerWithoutUI` additionally exercises
normal background conflict discovery, hidden runner command selection and
session-secret setup, authenticated worker IPC and the actual background Engine.
It does not call Enqueue, Process or SyncEntry directly. Hosting uses test
processes/goroutines and a synthetic provider, so packaged-process/native runtime
acceptance is still a separate external gate.
