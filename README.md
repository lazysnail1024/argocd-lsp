# argocd-lsp

[![Native LSP acceptance](https://github.com/lazysnail1024/argocd-lsp/actions/workflows/native.yml/badge.svg)](https://github.com/lazysnail1024/argocd-lsp/actions/workflows/native.yml)
[![Release](https://img.shields.io/github/v/release/lazysnail1024/argocd-lsp?include_prereleases)](https://github.com/lazysnail1024/argocd-lsp/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Offline Language Server Protocol (LSP) server and static-analysis CLI for **Argo CD** (`argocd-ls`).

Provides local YAML diagnostics, schema-aware completion, hover documentation, cross-file navigation, safe refactoring, version compatibility explanations, and explicit Helm chart validation for Argo CD `Application`, `AppProject`, and `ApplicationSet` manifests—with zero cluster access required.

> **Using Zed?** Install the precompiled Zed extension from [`lazysnail1024/zed-argocd`](https://github.com/lazysnail1024/zed-argocd).

## Showcase: What `argocd-ls` Catches

Given an `Application` that mixes a removed `source.ksonnet` block with a newer `syncPolicy.automated.enabled` field and references an unbound project:

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: guestbook
  namespace: argocd
spec:
  project: missing-proj
  source:
    repoURL: https://github.com/argoproj/argocd-example-apps.git
    path: guestbook
    ksonnet:
      environment: prod
  destination:
    server: https://kubernetes.default.svc
    namespace: guestbook
  syncPolicy:
    automated:
      enabled: true
```

Running `argocd-ls check --root . --format human` reports:

```text
Files analyzed: 1; resources analyzed: 1; analysis complete.
file:///.../app.yaml:12:7: error [SCHEMA_VERSION_COMBINATION] This field combination is not declared by any supported Argo CD release
file:///.../app.yaml:7:12: info [CD_PROJECT_NAMESPACE_UNBOUND] Local project candidates are available for navigation; project policy and reverse references require an explicit controlPlaneNamespace in .argocd-ls.yaml
```

Want to know which Argo CD releases accept a manifest under modeled schema and local rules?

```sh
argocd-ls explain-compatibility --root . --file app.yaml
```

## Capabilities

| Area | What Is Supported |
| --- | --- |
| **Offline CRD Catalog** | **370 bundled Argo CD releases (`2.0.0` - `3.6.1`)** for `Application`, `AppProject`, and `ApplicationSet`. Default `auto` mode validates each resource against complete supported releases rather than a permissive union; exact `targetVersion` pinning is optional. |
| **Static Domain Rules** | Application/AppProject consistency checks, multi-source `ref` / `$values` validation, supported static `ApplicationSet` variants, explicitly mapped local repository checks, and YAML alias/merge provenance tracking. |
| **Editor Intelligence** | Compiled-schema field & enum completion, hover docs, document symbols, bounded workspace symbol search, local namespace-labelled `AppProject` definition candidates, and `$values` reference navigation. |
| **Safe Edits & Rename** | Versioned Quick Fixes for field typos, enum values, project targets, and version pins; private multi-source `ref` rename; verified cross-file `AppProject` rename (requires closed complete scope, explicit `controlPlaneNamespace`, unique exact bindings, and versioned open buffers). |
| **Analysis & Compatibility Explanations** | Read-only `argocd/analysisStatus` (buffer, owning root/scope, indexing phase, document vs workspace completeness, typed rename refusal reasons) and whole-resource `explain-compatibility` candidate reports. |
| **Responsive Multi-Repo Indexing** | Current-buffer diagnostics never wait on full parent-directory scans. Bounded foreground lanes (4 light / 1 heavy), resumable scanning, and compact summary facts keep large multi-repository workspaces responsive. |

## Helm Sources and Explicit Rendering

- **Conservative source navigation:** Plain YAML inside charts receives full analysis. Raw Helm templates support read-only definition navigation for static `spec.project`, source `ref`, and explicitly mapped `valueFiles` fields when non-key fields use single-line scalar expressions (including common Sprig pipes and single-line `include`); control flow (`if`/`range`/`with`/`define`), multi-line block injections (`toYaml | nindent`, `include ... | nindent`), and dynamic keys safely withhold navigation instead of guessing.
- **Explicit chart rendering (Helm 3 & 4):** Never triggered implicitly on open or save. Run `argocd-ls render-check` or invoke **Render chart and check Argo CD (saved files)** from your editor's code actions (with optional named `renderProfiles` in `.argocd-ls.yaml` `schemaVersion: 2`). Generated artifacts are tracked in a verified user cache inspected/cleaned with `argocd-ls render-cache`.

## CLI Commands & Configuration

| Command | Purpose |
| --- | --- |
| `argocd-ls serve --stdio` | Start the JSON-RPC 2.0 LSP server over stdio |
| `argocd-ls check [--root DIR] [--format human\|json]` | Run offline schema and static domain diagnostics |
| `argocd-ls explain-compatibility --root DIR --file FILE` | List compatible Argo CD release candidates and exclusion reasons |
| `argocd-ls explain-config [--root DIR] [--file FILE]` | Inspect effective `.argocd-ls.yaml`, root/scope ownership, and targets |
| `argocd-ls render-check [--profile NAME] [--format json]` | Explicitly render a Helm chart and validate generated YAML |
| `argocd-ls render-cache [--remove DIR]` | List or safely remove verified generated render directories |
| `argocd-ls version --json` | Print server version, source commit, catalog hash, and supported releases |

Optional project configuration (`.argocd-ls.yaml`):

```yaml
schemaVersion: 2
targetVersion: "auto" # or an exact release such as "3.4.13"
controlPlaneNamespace: argocd
referencePolicy: closed
scopes:
  - name: platform
    include: ["apps/**", "projects/**"]
```

## Scope & Non-Goals

- **100% local and offline:** never connects to a Kubernetes cluster, never queries Argo CD APIs, and never executes controllers or dynamic `ApplicationSet` generators.
- **Explicit safety boundaries:** alias-derived, merged, or ambiguous YAML origins never receive guessed edits; partial workspace discovery never claims absence or cross-file rename safety.

## Ecosystem

| Repository | Role |
| --- | --- |
| [`lazysnail1024/argocd-lsp`](https://github.com/lazysnail1024/argocd-lsp) | Standalone Go language server & CLI for Argo CD (this repo) |
| [`lazysnail1024/zed-argocd`](https://github.com/lazysnail1024/zed-argocd) | Precompiled Zed editor extension & installer for Argo CD |
| [`lazysnail1024/argo-workflows-lsp`](https://github.com/lazysnail1024/argo-workflows-lsp) | Standalone Go language server & CLI for Argo Workflows |
| [`lazysnail1024/zed-argo-workflows`](https://github.com/lazysnail1024/zed-argo-workflows) | Precompiled Zed editor extension & installer for Argo Workflows |
| [`lazysnail1024/k8s-crd-toolkit`](https://github.com/lazysnail1024/k8s-crd-toolkit) | Shared Go core library (snapshots, YAML CST/projection, schema queries, index) |

## Documentation & Development

- [Configuration & `.argocd-ls.yaml`](docs/configuration.md)
- [Multi-version support & compatibility explanations](docs/multi-version-support.md)
- [Zed multi-root workspaces](docs/zed-workspaces.md)
- [Performance & work tracing (`ARGOCD_LS_TRACE=1`)](docs/performance.md)
- [Distribution, releases & troubleshooting](docs/distribution.md)
- [Contributor build, lint & test guide](DEVELOPMENT.md) · [Documentation index](docs/README.md) · [Pinned toolkit contract](contracts/toolkit-design-8.md)

## License

[MIT](LICENSE). Embedded CRD schemas and Go dependencies retain their upstream licenses.
