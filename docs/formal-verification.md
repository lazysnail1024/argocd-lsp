# Formal Verification (TLA+)

Native TLA+ specifications live under [`formal/tla/`](../formal/tla/) and map the concurrency, proof-validation, filesystem, and transport protocols of `argocd-lsp` at lock/syscall grain. Every CI model configuration runs exhaustively with TLC deadlock checking enabled, and real Go execution traces are validated directly against the behavioral specifications via `INSTANCE`-bound NDJSON trace validators under [`formal/tla/trace/`](../formal/tla/trace/).

## Behavioral Models

| Module | Go Implementation Scope | Properties Checked |
| --- | --- | --- |
| [`ToolkitDocuments.tla`](../formal/tla/ToolkitDocuments.tla) + [`ToolkitDocumentsCheck.tla`](../formal/tla/ToolkitDocumentsCheck.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`workspace.Documents`) | Single `serial` allocated on `BeginRead`, `Entries` before `ErrOverlay` priority, overlay authority, `Invalidate` vs `DiscardRead`, byte/entry limits |
| [`ToolkitIndex.tla`](../formal/tla/ToolkitIndex.tla) + [`ToolkitIndexCheck.tla`](../formal/tla/ToolkitIndexCheck.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`index.Index`) | `Begin`/`Commit`/`Reuse`/`Remove` tickets, `IndexRemove` self-inclusion in `affected`, `ErrLimit`, 3-scope migration intermediate scope generation bump, empty-scope global `gen` |
| [`ToolkitWorkQueue.tla`](../formal/tla/ToolkitWorkQueue.tla) + [`ToolkitWorkQueueCheck.tla`](../formal/tla/ToolkitWorkQueueCheck.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`workspace.WorkQueue`, `Membership`) | Coalescing priorities, active vs retired reservations, `ScanPass` missing sweep |
| [`FilesystemModel.tla`](../formal/tla/FilesystemModel.tla) | Inode / `os.Root` handle model | Directory-inode handles (`dirMap`), regular vs symlink kinds, `SameFile` identity |
| [`IndexCoord.tla`](../formal/tla/IndexCoord.tla) | [`internal/lsp/index_coord.go`](../internal/lsp/index_coord.go) | Lock-grain 3-phase `process` across 2 URIs and 2 concurrent workers (with worker symmetry), counter conservation (`pending`, `readPending`, `scopeReads`, `scopeInvalid`, `issues`, `summaryBytes`), `scopeComplete` soundness, Phase 3 diagnostics budget overflow `projectGeneration` + `finalDomain` |
| [`ProofProtocol.tla`](../formal/tla/ProofProtocol.tla) | [`internal/lsp/server.go`](../internal/lsp/server.go), [`internal/lsp/index_coord.go`](../internal/lsp/index_coord.go), [`internal/lsp/handlers_render.go`](../internal/lsp/handlers_render.go) | Stale query/hover/symbol/render acceptance gates (`readProof`, `symbolReadProof`, `renderProof`) including off-loop render revalidation |
| [`LSPServer.tla`](../formal/tla/LSPServer.tla) | [`internal/lsp/server.go`](../internal/lsp/server.go) | 2-URI dual-track diagnostic publication lattice, slot bounds, cross-refusal/close/reopen strictly monotonic buffer revisions synchronized with `Documents.serial`, temporal diagnostic convergence |
| [`AnalyzeRunner.tla`](../formal/tla/AnalyzeRunner.tla) | [`internal/lsp/analyze_runner.go`](../internal/lsp/analyze_runner.go) | 2-root rollback and post-loop empty diagnostic publication, unowned buffer isolation |
| [`RenderCacheFS.tla`](../formal/tla/RenderCacheFS.tla) | [`internal/rendercache/cache.go`](../internal/rendercache/cache.go) | Syscall-grain `Create`/`Write`/`Seal`/`Abort`/`Remove` with `AllowSameUIDSwap = TRUE`, split `.write-*` temp creation + `Rename` crash recovery, empty markerless directory recovery, honest POSIX `unlinkat` TOCTOU boundary |
| [`RenderWorkflow.tla`](../formal/tla/RenderWorkflow.tla) | [`internal/cli/cmd_render.go`](../internal/cli/cmd_render.go) | Pre-persist `verifyArtifact` + `checkUnchanged` ordering preventing torn clean `report.json`, split `Lstat` vs `Link`/`Rename`/`Remove` under symlink adversary, honest POSIX `renameat`/`unlinkat` TOCTOU boundary |
| [`WorkspaceLoad.tla`](../formal/tla/WorkspaceLoad.tla) | [`internal/workspace/load.go`](../internal/workspace/load.go) | Parallel reader `atomicRem` budget, context cancellation guard (no wasted post-cancel retries), `FileMax` (`INPUT_INCOMPLETE`), buffer release, serial-parallel error parity (`WorkspaceLoad_Parity.cfg`) |
| [`WorkspaceConfig.tla`](../formal/tla/WorkspaceConfig.tla) | [`internal/workspace/config.go`](../internal/workspace/config.go), [`internal/analysis/schema.go`](../internal/analysis/schema.go) | Concurrent `SchemaCache` singleflight + LRU liveness, including `CompatibilityAnalyzer.prepared` direct `insertLocked` |
| [`TransportFraming.tla`](../formal/tla/TransportFraming.tla) | [`internal/lsp/transport.go`](../internal/lsp/transport.go) | JSON-RPC framing limits (including 8192-byte header cap) and shutdown/exit code transitions |

## Go-to-TLA+ NDJSON Trace Validation

Real Go executions emit NDJSON traces validated directly against the original behavioral specs via `INSTANCE` and `CommunityModules` (`Json`, `IOUtils`):

| Trace Validator | Bound Behavioral Spec | Go Trace Emitter | Positive & Negative Controls |
| --- | --- | --- | --- |
| [`LSPServerTraceValidate.tla`](../formal/tla/trace/LSPServerTraceValidate.tla) | `LSPServer` | [`internal/lsp/trace_conformance_test.go`](../internal/lsp/trace_conformance_test.go) (`TestEmitLSPServerTLATrace`) | Multi-change budget refusal + close/reopen monotonic revision, workspace-first vs document-second non-downgrade, slot bounds, root removal; negative controls inject revision regression and workspace downgrade |
| [`IndexCoordTraceValidate.tla`](../formal/tla/trace/IndexCoordTraceValidate.tla) | `IndexCoord` | [`internal/lsp/trace_conformance_test.go`](../internal/lsp/trace_conformance_test.go) (`TestEmitIndexCoordTLATrace`) | 2-URI/2-worker scan, concurrent reads + `deferredDomain`, `enqueueReadyDomain`, real Phase 3 diagnostics budget overflow (`projectGeneration` + `finalDomain` + `enqueueAffected`), recovery; negative controls omit `projectGeneration` bump and reorder worker phases |
| [`RenderCacheFSTraceValidate.tla`](../formal/tla/trace/RenderCacheFSTraceValidate.tla) | `RenderCacheFS` | [`internal/rendercache/trace_conformance_test.go`](../internal/rendercache/trace_conformance_test.go) (`TestEmitRenderCacheTLATraces`) | `.write-*` pre-rename crash recovery, post-marker-unlink empty-dir recovery, `Store.Abort()` mark-before-unlink, foreign file refusal; negative controls falsify foreign acceptance and swap unlink order |

Pure static-semantics properties (full vs compact `Summary` homomorphism, multi-version schema `auto` vs `CompatibilityAnalyzer` parity, safe project rename/fix preconditions, and CLI `0`/`1`/`2`/`3` exit codes) are tested directly against the real Go implementations via property and differential suites rather than zero-transition TLA+ modules:

- [`internal/analysis/formal_conformance_test.go`](../internal/analysis/formal_conformance_test.go)
- [`internal/cli/formal_conformance_test.go`](../internal/cli/formal_conformance_test.go)
- [`internal/lsp/formal_conformance_test.go`](../internal/lsp/formal_conformance_test.go)
- [`internal/lsp/audit_regression_test.go`](../internal/lsp/audit_regression_test.go)
- [`internal/rendercache/formal_conformance_test.go`](../internal/rendercache/formal_conformance_test.go)
- [`internal/workspace/formal_conformance_test.go`](../internal/workspace/formal_conformance_test.go)

## Running SANY2, TLC, and Trace Validation

With Java 21, `tla2tools.jar` (SHA-256 `f2f243b0a8207e164e7291ef14d0c1fae7be9c7ff00f3b613a72fc407ac4e22a`), and `CommunityModules-deps.jar` (SHA-256 `8271a0f6aeba89b4491c597a19ddf9c08e38405455d767af622d887892f4d71d`) installed outside the repository, run the full verification suite enforced by the `formal-tla` job in [`.github/workflows/native.yml`](../.github/workflows/native.yml):

```sh
TLA2TOOLS_JAR=/path/to/tla2tools.jar \
TLA_COMMUNITY_JAR=/path/to/CommunityModules-deps.jar \
go run -mod=readonly ./tools/devtool formal-tla
```

`devtool formal-tla` fails closed if either JAR's SHA-256 digest does not match its pinned checksum, runs SANY2 on all behavioral and trace-validator modules, exhaustively model-checks all 13 behavioral configurations with deadlock checking enabled, generates fresh real Go NDJSON traces, verifies all positive traces pass TLC, and verifies all tampered negative-control traces fail TLC with the expected violation.
