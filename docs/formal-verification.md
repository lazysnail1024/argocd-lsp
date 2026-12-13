# Formal Verification (TLA+)

Native TLA+ specifications live under [`formal/tla/`](../formal/tla/) and map the concurrency, proof-validation, filesystem, and transport protocols of `argocd-lsp` at lock/syscall grain. Every CI model configuration runs exhaustively with TLC deadlock checking enabled, and real Go execution traces are validated directly against the behavioral specifications via `INSTANCE`-bound NDJSON trace validators under [`formal/tla/trace/`](../formal/tla/trace/).

## Behavioral Models

| Module | Go Implementation Scope | Properties Checked |
| --- | --- | --- |
| [`ToolkitDocuments.tla`](../formal/tla/ToolkitDocuments.tla) + [`ToolkitDocumentsCheck.tla`](../formal/tla/ToolkitDocumentsCheck.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`workspace.Documents`) | Single `serial` allocated on `BeginRead`, `Entries` before `ErrOverlay` priority, overlay authority, `Invalidate` vs `DiscardRead`, byte/entry limits |
| [`ToolkitIndex.tla`](../formal/tla/ToolkitIndex.tla) + [`ToolkitIndexCheck.tla`](../formal/tla/ToolkitIndexCheck.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`index.Index`) | `Begin`/`Commit`/`Reuse`/`Remove` tickets, `IndexRemove` self-inclusion in `affected`, `ErrLimit`, 3-scope migration intermediate scope generation bump, empty-scope global `gen` |
| [`ToolkitWorkQueue.tla`](../formal/tla/ToolkitWorkQueue.tla) + [`ToolkitWorkQueueCheck.tla`](../formal/tla/ToolkitWorkQueueCheck.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`workspace.WorkQueue`, `Membership`) | Coalescing priorities, active vs retired reservations, `ScanPass` missing sweep |
| [`FilesystemModel.tla`](../formal/tla/FilesystemModel.tla) | Inode / `os.Root` handle model | Directory-inode handles (`dirMap`), regular vs symlink kinds, `SameFile` identity |
| [`IndexCoord.tla`](../formal/tla/IndexCoord.tla) | [`internal/lsp/index_coord.go`](../internal/lsp/index_coord.go) | Lock-grain 3-phase `process` across 2 URIs and 2 concurrent workers (with worker symmetry), counter conservation (`pending`, `readPending`, `scopeReads`, `scopeInvalid`, `issues`, `summaryBytes`), `scopeComplete` soundness, `file.schema` preservation across `EnqueueReadyDomain` (`OverflowDiagnosticPreserved`), state-based `ProjectGenSoundness`, Phase 3 diagnostics budget overflow + post-scan concurrent edit reachability (`facts.gen <= 9`) |
| [`ProofProtocol.tla`](../formal/tla/ProofProtocol.tla) | [`internal/lsp/server.go`](../internal/lsp/server.go), [`internal/lsp/index_coord.go`](../internal/lsp/index_coord.go), [`internal/lsp/handlers_render.go`](../internal/lsp/handlers_render.go) | Stale query/hover/symbol/render acceptance gates (`readProof`, `symbolReadProof`, `renderProof`), independent `renderGen` preventing unrelated workspace index waves from exhausting render revalidation (`NoFalseRenderRevalidationFromIndex`), honest tracking of the unnotified post-`diskValid` silent disk-write window during `ResultReady` (`asyncRenderPostValidateDiskRace`) |
| [`LSPServer.tla`](../formal/tla/LSPServer.tla) | [`internal/lsp/server.go`](../internal/lsp/server.go) | 2-URI dual-track diagnostic publication lattice, split worker slot release (`WorkerReleaseSlot`) vs event-loop delivery (`FinishReq`), `Documents.Open` `ErrLimit` refusal and background `BeginRead` serial advances, cross-refusal/close/reopen (`MaxClientOps = 4`) strictly monotonic buffer revisions synchronized with `Documents.serial`, temporal diagnostic convergence |
| [`AnalyzeRunner.tla`](../formal/tla/AnalyzeRunner.tla) | [`internal/lsp/analyze_runner.go`](../internal/lsp/analyze_runner.go) | 2-root rollback and post-loop empty diagnostic publication, unowned buffer isolation |
| [`RenderCacheFS.tla`](../formal/tla/RenderCacheFS.tla) | [`internal/rendercache/cache.go`](../internal/rendercache/cache.go) | Syscall-grain staged `Create` (`.creating-*` + manifest + atomic `Rename` to `chart-*`), `Write`, split `Seal` (`.write-*` creation + atomic `Rename` + crash recovery including mid-removal retry), split `Abort`, `Remove` with `AllowSameUIDSwap = TRUE`, strict manifest-backed ownership refusing unproved empty markerless `chart-*` directories; explicitly scopes unrecovered fail-closed boundaries (`partialUnsealedTempCrash` for partial/empty `.write-*` on unsealed entries, `emptyDirAfterMarkerCrash` after marker unlink, and POSIX `unlinkat` TOCTOU) |
| [`RenderWorkflow.tla`](../formal/tla/RenderWorkflow.tla) | [`internal/cli/cmd_render.go`](../internal/cli/cmd_render.go) | State-based safety invariants (`NoPrematureCleanReport`, `NoTornRenderEvidence`, `ExclusiveLockMutualExclusion`) and action property (`NoCustomOutputSymlinkRace`), external lock tampering (`ExternalTamperLockDelete`/`ExternalTamperLockReplace`), pre-persist `verifyArtifact` + `checkUnchanged` ordering, explicit `PostPersistVerify` secondary `persist` failure boundary (`postPersistSecondFail`), and honest POSIX `renameat`/`unlinkat` TOCTOU boundaries |
| [`WorkspaceLoad.tla`](../formal/tla/WorkspaceLoad.tla) | [`internal/workspace/load.go`](../internal/workspace/load.go) | Parallel reader `atomicRem` budget, context cancellation guard (no wasted post-cancel retries), `FileMax` (`INPUT_INCOMPLETE`), buffer release, serial-parallel error parity (`WorkspaceLoad_Parity.cfg`) |
| [`WorkspaceConfig.tla`](../formal/tla/WorkspaceConfig.tla) | [`internal/workspace/config.go`](../internal/workspace/config.go), [`internal/analysis/schema.go`](../internal/analysis/schema.go) | Concurrent `SchemaCache` singleflight + LRU liveness, including `CompatibilityAnalyzer.prepared` direct `insertLocked` |
| [`TransportFraming.tla`](../formal/tla/TransportFraming.tla) | [`internal/lsp/transport.go`](../internal/lsp/transport.go) | Chunked `bufio.Reader.ReadSlice('\n')` + `bufio.ErrBufferFull` header line reassembly up to the 8192-byte cap (scaled to `BufSize = 2`, `MaxHeaderBytes = 6`, `MaxBodyBytes = 2`), EOF/truncation handling, body size caps, and shutdown/exit code transitions |

## Go-to-TLA+ NDJSON Trace Validation

Real Go executions emit NDJSON traces validated directly against the original behavioral specs via `INSTANCE` and `CommunityModules` (`Json`, `IOUtils`):

| Trace Validator | Bound Behavioral Spec | Go Trace Emitter | Positive & Negative Controls |
| --- | --- | --- | --- |
| [`LSPServerTraceValidate.tla`](../formal/tla/trace/LSPServerTraceValidate.tla) | `LSPServer` | [`internal/lsp/trace_conformance_test.go`](../internal/lsp/trace_conformance_test.go) (`TestEmitLSPServerTLATrace`) | Multi-change budget refusal + close/reopen monotonic revision, workspace-first vs document-second non-downgrade, split `workerReleaseSlot` + `finishReq` slot synchronization, root removal; negative controls inject revision regression, workspace downgrade, and illegal `finishReq`-before-`workerReleaseSlot` transition order (TLC deadlock) |
| [`IndexCoordTraceValidate.tla`](../formal/tla/trace/IndexCoordTraceValidate.tla) | `IndexCoord` | [`internal/lsp/trace_conformance_test.go`](../internal/lsp/trace_conformance_test.go) (`TestEmitIndexCoordTLATrace`) | Real `ws.advance()` closed loop across 2 URIs/2 workers, concurrent reads + `deferredDomain`, `enqueueReadyDomain`, Phase 3 diagnostics budget overflow preserving `file.schema` and `file.diagnostics` through follow-up `read = false` pass, and recovery; negative controls omit `projectGeneration` bump, wipe overflow `schema`/`diagCount` to `0`, reorder worker phases (TLC deadlock), and inject illegal `enqueueReadyDomain` while workers are active (TLC deadlock) |
| [`RenderCacheFSTraceValidate.tla`](../formal/tla/trace/RenderCacheFSTraceValidate.tla) | `RenderCacheFS` | [`internal/rendercache/trace_conformance_test.go`](../internal/rendercache/trace_conformance_test.go) (`TestEmitRenderCacheTLATraces`) | Staged `.creating-*` creation under concurrent `Remove()`, split `Store.Seal()` `.write-*` pre-rename crash recovery, `Remove()` `.write-*` pre-rename crash recovery, `Store.Abort()` mark-before-unlink, foreign file refusal, and external empty markerless `chart-*` dir refusal (verifying real SHA-256 content hashes); negative controls falsify foreign acceptance, falsify empty markerless acceptance, and swap unlink order (TLC deadlock) |

Pure static-semantics properties (full vs compact `Summary` homomorphism, multi-version schema `auto` vs `CompatibilityAnalyzer` parity, safe project rename/fix preconditions, and CLI `0`/`1`/`2`/`3` exit codes) are tested directly against the real Go implementations via property and differential suites rather than zero-transition TLA+ modules:

- [`internal/analysis/formal_conformance_test.go`](../internal/analysis/formal_conformance_test.go)
- [`internal/cli/formal_conformance_test.go`](../internal/cli/formal_conformance_test.go)
- [`internal/lsp/formal_conformance_test.go`](../internal/lsp/formal_conformance_test.go)
- [`internal/lsp/audit_regression_test.go`](../internal/lsp/audit_regression_test.go)
- [`internal/rendercache/formal_conformance_test.go`](../internal/rendercache/formal_conformance_test.go)
- [`internal/workspace/formal_conformance_test.go`](../internal/workspace/formal_conformance_test.go)

## Running SANY2, TLC, and Trace Validation

With Java 21, `tla2tools.jar` (SHA-256 `60f4f0a3d591b159868005c3a00c76859b4cd709a8a7817a414b6e9380f0875f`), and `CommunityModules-deps.jar` (SHA-256 `8271a0f6aeba89b4491c597a19ddf9c08e38405455d767af622d887892f4d71d`) installed outside the repository, run the full verification suite enforced by the `formal-tla` job in [`.github/workflows/native.yml`](../.github/workflows/native.yml):

```sh
TLA2TOOLS_JAR=/path/to/tla2tools.jar \
TLA_COMMUNITY_JAR=/path/to/CommunityModules-deps.jar \
go run -mod=readonly ./tools/devtool formal-tla
```

`devtool formal-tla` fails closed if either JAR's SHA-256 digest does not match its pinned checksum, runs SANY2 on all behavioral and trace-validator modules, exhaustively model-checks all 13 behavioral configurations with deadlock checking enabled, generates fresh real Go NDJSON traces, verifies all positive traces pass TLC, and verifies all tampered negative-control traces fail TLC with the expected violation.
