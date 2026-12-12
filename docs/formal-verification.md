# Formal Verification (TLA+)

Native TLA+ specifications live under [`formal/tla/`](../formal/tla/) and map the concurrency, proof-validation, filesystem, and static-semantics subsystems of `argocd-lsp` at lock/syscall grain.

## Module Inventory

| Module | Go Implementation Scope | Properties Checked |
| --- | --- | --- |
| [`ToolkitSource.tla`](../formal/tla/ToolkitSource.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`source`, `edit`) | Span bounds, monotonic revisions, non-conflicting atomic edit plans |
| [`ToolkitDocuments.tla`](../formal/tla/ToolkitDocuments.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`workspace.Documents`) | Authoritative overlays, `ReadTicket` superseding, `Invalidate` vs `DiscardRead`, byte/entry limits |
| [`ToolkitIndex.tla`](../formal/tla/ToolkitIndex.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`index.Index`) | `Begin`/`Commit`/`Reuse`/`Remove` tickets, retained pending summaries, scope generations, reverse dependents |
| [`ToolkitWorkQueue.tla`](../formal/tla/ToolkitWorkQueue.tla) | [`contracts/toolkit-design-8.md`](../contracts/toolkit-design-8.md) (`workspace.WorkQueue`, `Membership`) | Coalescing priorities, active vs retired reservations, `ScanPass` missing sweep |
| [`FilesystemModel.tla`](../formal/tla/FilesystemModel.tla) | Inode / `os.Root` handle model | Directory-inode handles, regular vs symlink kinds, `SameFile` identity |
| [`IndexCoord.tla`](../formal/tla/IndexCoord.tla) | [`internal/lsp/index_coord.go`](../internal/lsp/index_coord.go) | Lock-grain 3-phase `process`, counter conservation (`pending`, `readPending`, `scopeReads`, `scopeInvalid`, `issues`, `summaryBytes`), `scopeComplete` soundness |
| [`ProofProtocol.tla`](../formal/tla/ProofProtocol.tla) | [`internal/lsp/server.go`](../internal/lsp/server.go), [`internal/lsp/index_coord.go`](../internal/lsp/index_coord.go), [`internal/lsp/handlers_render.go`](../internal/lsp/handlers_render.go) | Stale query/hover/symbol/render acceptance gates (`readProof`, `symbolReadProof`, `renderProof`) |
| [`LSPServer.tla`](../formal/tla/LSPServer.tla) | [`internal/lsp/server.go`](../internal/lsp/server.go) | Dual-track diagnostic publication lattice, slot bounds, monotonic buffer revisions, temporal convergence |
| [`AnalyzeRunner.tla`](../formal/tla/AnalyzeRunner.tla) | [`internal/lsp/analyze_runner.go`](../internal/lsp/analyze_runner.go) | Root rollback and post-loop empty diagnostic publication, unowned buffer isolation |
| [`RenderCacheFS.tla`](../formal/tla/RenderCacheFS.tla) | [`internal/rendercache/cache.go`](../internal/rendercache/cache.go) | Syscall-grain `Create`/`Write`/`Seal`/`Remove` under filesystem adversary |
| [`RenderWorkflow.tla`](../formal/tla/RenderWorkflow.tla) | [`internal/cli/cmd_render.go`](../internal/cli/cmd_render.go) | Concurrent `--output` custom directory evidence consistency and `Lstat -> Rename` race |
| [`WorkspaceLoad.tla`](../formal/tla/WorkspaceLoad.tla) | [`internal/workspace/load.go`](../internal/workspace/load.go) | Parallel reader `atomicRem` budget, cancellation retries, serial-parallel error parity |
| [`SummaryHomomorphism.tla`](../formal/tla/SummaryHomomorphism.tla) | [`internal/analysis/summary.go`](../internal/analysis/summary.go), [`internal/analysis/domain.go`](../internal/analysis/domain.go), [`internal/analysis/rename.go`](../internal/analysis/rename.go), [`internal/analysis/queries.go`](../internal/analysis/queries.go) | Full vs compact document equivalence for `Domain`, `PrepareProjectRename`, and `UnknownPaths` parity |
| [`MultiVersionSchema.tla`](../formal/tla/MultiVersionSchema.tla) | [`internal/assets/assets.go`](../internal/assets/assets.go), [`internal/analysis/analyze.go`](../internal/analysis/analyze.go), [`internal/analysis/compatibility.go`](../internal/analysis/compatibility.go) | `auto` mode vs `CompatibilityAnalyzer` candidate intersection and `pinSafe` soundness |
| [`SafeRefactor.tla`](../formal/tla/SafeRefactor.tla) | [`internal/analysis/rename.go`](../internal/analysis/rename.go), [`internal/analysis/fixes.go`](../internal/analysis/fixes.go), [`internal/lsp/handlers_actions.go`](../internal/lsp/handlers_actions.go) | Origin provenance guards, `default` refusal, closed-scope rename preconditions |
| [`WorkspaceConfig.tla`](../formal/tla/WorkspaceConfig.tla) | [`internal/workspace/config.go`](../internal/workspace/config.go), [`internal/analysis/schema.go`](../internal/analysis/schema.go) | Multi-root ownership and concurrent `SchemaCache` singleflight + LRU liveness |
| [`TransportFraming.tla`](../formal/tla/TransportFraming.tla) | [`internal/lsp/transport.go`](../internal/lsp/transport.go) | JSON-RPC framing limits and shutdown/exit code transitions |
| [`CLIExitProtocol.tla`](../formal/tla/CLIExitProtocol.tla) | [`internal/cli/cmd_check.go`](../internal/cli/cmd_check.go), [`internal/cli/cmd_compat.go`](../internal/cli/cmd_compat.go) | CLI exit code (`0`/`1`/`2`/`3`) completeness contract |

## Running TLC

With Java 21 and `tla2tools.jar` installed outside the repository, run the full SANY2 + TLC suite (the same check enforced by the `formal-tla` job in [`.github/workflows/native.yml`](../.github/workflows/native.yml)):

```sh
TLA2TOOLS_JAR=/path/to/tla2tools.jar go run -mod=readonly ./tools/devtool formal-tla
```

To run a single model directly:

```sh
java -XX:+UseParallelGC -DTLA-Library=formal/tla -cp /path/to/tla2tools.jar tlc2.TLC \
  -workers auto -cleanup -noGenerateSpecTE \
  -config formal/tla/ProofProtocol.cfg formal/tla/ProofProtocol.tla
```

Executable Go regression and conformance tests live in:

- [`internal/analysis/formal_conformance_test.go`](../internal/analysis/formal_conformance_test.go)
- [`internal/cli/formal_conformance_test.go`](../internal/cli/formal_conformance_test.go)
- [`internal/lsp/formal_conformance_test.go`](../internal/lsp/formal_conformance_test.go)
- [`internal/rendercache/formal_conformance_test.go`](../internal/rendercache/formal_conformance_test.go)
- [`internal/workspace/formal_conformance_test.go`](../internal/workspace/formal_conformance_test.go)
