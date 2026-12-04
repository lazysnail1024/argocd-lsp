# Test contracts and execution boundaries

All verification runs in pure Go (`go test -mod=vendor ...`) with zero Python
runtime dependencies. Semantic and protocol E2E suites use a hybrid `gopls`-style
model:

- **Parallel in-process E2E (`io.Pipe` JSON-RPC 2.0 & `cli.RunWithOptions`)**:
  protocol, multi-version catalog, domain matrix, schema query, alias projection,
  workspace ownership, navigation, rename, candidates, and version-pin suites run
  concurrently sharing a single read-only compiled `SchemaCache`.
- **Real OS subprocess E2E (`os/exec`)**: CLI exit codes and JSON/human output
  delivery, full 25-step framed stdio LSP lifecycle, closed-stdout exit handling,
  controlled `native-helper` renderer process-tree cleanup, checksum-pinned Helm
  3.19.0 and Helm 4.3.1 chart rendering, and native `devtool` build/package/release
  staging execute compiled native binaries as real OS processes.

## Coverage matrix

| Boundary | Go test / tool entry | Scope |
| --- | --- | --- |
| CLI, targets, readiness & config | `tests/e2e/cli_config_test.go` | `tests/cli-cases.json`, `tests/target-cases.json`, readiness & default `auto` envelope, scopes, globs, and configuration errors |
| Catalog provenance & multi-version | `tests/e2e/catalog_domain_test.go`, `internal/assets/catalog_test.go` | Offline `compat/catalog.lock.json` integrity, all 370 Argo CD releases (representatives in `-short`), `auto` whole-release combinations & LSP queries, `tests/domain-matrix-cases.json`, static Helm skipping, and live LSP version transitions |
| Schema queries & YAML projection | `tests/e2e/schema_projection_test.go`, `internal/analysis/` | `tests/fixtures/contracts/schema-query/cases.json` (+ `contract.json`), `tests/schema-query-repair-cases.json`, `tests/schema-query-boundary-cases.json`, `tests/alias-projection-cases.json`, CRLF/UTF-16 sibling edits, and parser depth recovery |
| LSP lifecycle, workspace & observability | `tests/e2e/lsp_lifecycle_workspace_test.go`, `internal/lsp/` (`-race`) | Full 25-case real-subprocess stdio LSP lifecycle, nested roots, watcher invalidation, and `ARGOCD_LS_TRACE=1` work accounting + `$/cancelRequest` recovery |
| Navigation, edits, status & pins | `tests/e2e/lsp_navigation_editing_test.go` | Local `$ref` rename, workspace symbols, 128-request burst backpressure, all 15 multi-file `AppProject` rename scenarios, `argocd/analysisStatus`, `explain-compatibility` + `tests/fixtures/compatibility-check-before.json` frozen oracle + `devtool compat-metadata --check`, unbound reference candidates + `window/showDocument`, and v1/v2 configuration version pins |
| Rendering, budgets & native packaging | `tests/e2e/render_process_packaging_test.go`, `tools/devtool/` | `native-helper` descendant cleanup, render-vs-check parity, closed stdout exit 2, retained input budgets, real Helm 3.19.0 & Helm 4.3.1 named profiles + `render-cache`, and isolated `devtool` `native-build` / `native-package` / `release-stage` / `release-collect` across 5 platforms |
| Zed adapter, snippets & installer | [`lazysnail1024/zed-argocd`](https://github.com/lazysnail1024/zed-argocd) | Pure Rust `cargo xtask` packaging, snippet verification against the pinned native server, and installer E2E |

## Repeatable E2E artifacts

Set `ARGOCD_E2E_REPORT=/path/to/report.json` when running `go test ./tests/e2e/...`.
`TestMain` writes a structured JSON report recording the platform, Go version,
tested `argocd-ls` binary SHA-256, test counts, per-test transport mode, elapsed
milliseconds, and pass/fail status even when a test fails.

In CI ([.github/workflows/native.yml](../.github/workflows/native.yml)):

- `linux/amd64` executes the full suite (all 370 catalog releases, `-race` on
  `internal/lsp` and `internal/workspace`, real Helm 3.19.0 and Helm 4.3.1,
  subprocess process cleanup, and packaging/release controls).
- `linux/arm64`, `darwin/amd64`, `darwin/arm64`, and `windows/amd64` each build
  and stage native release assets and run `go test -mod=vendor -short ./tests/e2e/...`
  with `ARGOCD_TEST_PACKAGING=1`.
- The final gate job (`Verify complete native distribution` on PRs) verifies all
  five platform E2E reports match their staged release binary SHA-256s and runs
  `devtool release-collect` to produce `SHA256SUMS`.
