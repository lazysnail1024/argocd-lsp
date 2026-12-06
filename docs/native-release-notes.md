# Argo CD language server - 0.0.1-alpha.9

This prerelease improves read-only `textDocument/definition` navigation for unrendered Helm templates and explicitly mapped local `repositories`, while keeping all diagnostic, rename, and performance boundaries intact.

- Relaxes single-line scalar expression projection in `HelmSourceDocuments` to support common Sprig pipelines and function calls (`quote`, `default`, `printf`, `trunc`, `trimSuffix`, `required`, single-line `include`) and non-newline-crossing inline whitespace trim markers while preserving exact byte offsets and line ranges; control flow (`if`/`range`/`with`/`define`), multi-line actions, block injections (`toYaml | nindent`, `include ... | nindent`), dynamic keys, and dynamic target fields remain conservatively withheld.
- Supplements `textDocument/definition` on static `spec.project` inside a valid Helm chart with an on-demand, zero-parse pre-screened scan of the chart's `templates/` directory, resolving static-name `AppProject` templates (preferring open buffers, skipping symlinks, isolating per-file failures, and merging deduplicated chart-local and workspace `s.facts` candidates with chart-local hits prioritized).
- Adds strict `O(1)` local file navigation for `helm.valueFiles[]` and `helm.fileParameters[].path` in `Application` and `ApplicationSet` manifests when `.argocd-ls.yaml` defines explicit `repositories` mappings: cursor-segmented routing on multi-source `$<ref>/<subpath>` (prefix jumps to `spec.sources[].ref`; `/<subpath>` jumps directly to the verified local regular file at `0:0` and falls back to `ref` when unmapped or absent) and static relative path resolution on single-source and multi-source entries, enforced with `filepath.EvalSymlinks` and workspace/repository containment checks.
- Keeps `didOpen`, `didChange`, background indexing, diagnostics, completion, hover, and cross-file rename/reference gates unchanged with zero added background memory or I/O overhead.

The five-second CLI deadline and existing memory, cancellation and foreground-query limits remain unchanged. The compatibility window remains **2.0.0-3.6.1** (370 bundled releases).

Native archives target Linux amd64/arm64, macOS amd64/arm64 and Windows amd64, with build/source records, original legal notices and `SHA256SUMS`.

Previous prerelease tags and downloads remain unchanged. Native, editor and distribution evidence remain separate acceptance boundaries; this release does not claim publication to the Zed extension store.
