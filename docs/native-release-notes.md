# Argo CD language server - 0.0.1-alpha.8

This prerelease upgrades the pinned shared `k8s-crd-toolkit` dependency to `v0.0.1-alpha.5` (`toolkit-design-8`), speeds up schema compilation and multi-branch `auto` queries, and refactors the Go server and CLI architecture for maintainability and runtime diagnostics.

- Upgrades `github.com/lazysnail1024/k8s-crd-toolkit` to published release `v0.0.1-alpha.5` (`toolkit-design-8`), replacing local schema compilation with upstream `schemacompile.CompileValue` and `Cache` (exact RFC 6901/3986 JSON Pointer locations, offline loader, Draft 2020) and significantly reducing multi-branch `auto` query latency and allocations (`schemaquery.Lookup` and `Cursor`).
- Splits monolithic packages (`internal/analysis`, `internal/lsp`, `internal/workspace`, `internal/cli`) into domain-focused files, replaces `panic`/`recover` control flow in production `internal/` packages with explicit Go error returns, introduces an explicit `lsp.Server` lifecycle with `querySnapshot`, and replaces untyped `map[string]any` payloads with typed structs.
- Adds structured `log/slog` logging (`internal/applog`, `serve --log-level` / `ARGOCD_LS_LOG_LEVEL`), optional loopback-only `pprof` diagnostics (`serve --pprof` / `ARGOCD_LS_PPROF`), non-fatal `.argocd-ls.yaml` deprecation notices in `explain-config`, descriptive subcommand `--help` output exiting `0`, and enriched `version` metadata (`goVersion`, `platform`, toolkit and catalog summary).
- Removes vendored dependencies and raw schema caches, switches builds and verification to `-mod=readonly`, and moves the Zed adapter to its standalone repository (`lazysnail1024/zed-argocd`).

The five-second CLI deadline and existing memory, cancellation and foreground-query limits remain unchanged. The compatibility window remains **2.0.0-3.6.1** (370 bundled releases).

Native archives target Linux amd64/arm64, macOS amd64/arm64 and Windows amd64, with build/source records, original legal notices and `SHA256SUMS`.

Previous prerelease tags and downloads remain unchanged. Native, editor and distribution evidence remain separate acceptance boundaries; this release does not claim publication to the Zed extension store.
