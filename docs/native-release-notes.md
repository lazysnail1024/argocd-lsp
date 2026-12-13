# Argo CD language server - 0.0.1

This first `0.0.1` native release adopts `k8s-crd-toolkit` `v0.0.1` (`toolkit-design-8`), adds a mandatory CI-enforced TLA+ formal verification and live Go-to-TLA+ NDJSON trace conformance suite, and delivers verified concurrency, proof-gating, render-cache, and analysis bug fixes discovered across three audit rounds.

- Upgrades `github.com/lazysnail1024/k8s-crd-toolkit` to `v0.0.1` (`41f6d94cbd7d136a92519e6c27cd71043d98b106`) with matching `contracts/toolkit.lock.json` and `contracts/toolkit-snapshot.json` digests.
- Adds mandatory SANY2 + TLC model checking (13 models with zero-warning enforcement) and live `-race` Go-to-TLA+ NDJSON trace validation (8 positive traces and 10 tampered negative controls) covering `LSPServer`, `IndexCoord`, `ProofProtocol`, `AnalyzeRunner`, `RenderCacheFS`, `RenderWorkflow`, `WorkspaceLoad`, `WorkspaceConfig`, and `TransportFraming`.
- Fixes verified concurrency, proof-protocol, and filesystem safety defects across `internal/lsp`, `internal/rendercache`, `internal/cli`, `internal/workspace`, and `internal/analysis`, including strict buffer-revision monotonicity across `ErrLimit` refusals and close/reopen cycles, independent `renderGen` revalidation gating, staged manifest-backed `rendercache` ownership and crash recovery, and pre/post-persist verification ordering in `render-check`.
- Retains all `0.0.1-alpha.9` Helm template and explicit local `repositories` definition navigation improvements, diagnostic/rename safety gates, five-second CLI deadline, and memory/cancellation limits across the **2.0.0-3.6.1** compatibility window (370 bundled Argo CD releases).

Native archives target Linux amd64/arm64, macOS amd64/arm64, and Windows amd64, with build/source records, original legal notices, and `SHA256SUMS`.

Previous prerelease tags and downloads remain unchanged. Native, editor, and distribution evidence remain separate acceptance boundaries; this release does not claim publication to the Zed extension store.
