# Development

These instructions apply to the checked-out source. Published native binaries
and the Zed adapter use the independent versions described in
[distribution](docs/distribution.md). See [architecture](docs/architecture.md)
for module ownership and [test contracts](tests/README.md) for execution and
evidence requirements.

## Native server

Use the Go version in [go.mod](go.mod) and a C compiler. CI pins host compiler
versions in [.github/workflows/native.yml](.github/workflows/native.yml). Go
dependencies and parser sources are vendored; the native build does not require
Python, Rust, Zed, or a sibling toolkit checkout.

```sh
go build -mod=vendor -o build/argocd-ls ./cmd/argocd-ls
go vet -mod=vendor ./cmd/... ./internal/... ./tools/... ./tests/...
./build/argocd-ls version --json
./build/argocd-ls check --root /path/to/yaml --format json
```

A direct `go build` produces a development executable. Distribution builds use
[tools/devtool](tools/devtool/) (`native-build`, `native-package`, `release-stage`,
and `release-collect`) to validate the toolchain, source inputs, identity,
dependency notices, and native archive. Release identity requires a clean
committed tree and the actual target host; cross-compilation does not replace
platform execution.

## Verification commands

Run internal package checks and the pure-Go hybrid E2E suite from the repository
root:

```sh
go test -mod=vendor -count=1 ./internal/assets ./internal/analysis ./internal/cli ./tools/...
go test -mod=vendor -race -count=1 ./internal/lsp ./internal/workspace
go run -mod=vendor ./tools/devtool compat-metadata --check
ARGOCD_E2E_REPORT=artifacts/e2e/report.json go test -mod=vendor -v -count=1 ./tests/e2e/...
```

To include real Helm 3/4 rendering and native build/package/release staging E2E:

```sh
go run -mod=vendor ./tools/devtool install-helm --major 3 --output artifacts/helm3
go run -mod=vendor ./tools/devtool install-helm --major 4 --output artifacts/helm4
ARGOCD_TEST_HELM3="$PWD/artifacts/helm3/helm" \
ARGOCD_TEST_HELM4="$PWD/artifacts/helm4/helm" \
ARGOCD_TEST_HELM_REQUIRED=1 \
ARGOCD_TEST_PACKAGING=1 \
ARGOCD_E2E_REPORT="$PWD/artifacts/e2e/report.json" \
  go test -mod=vendor -v -count=1 -timeout 15m ./tests/e2e/...
```

Fixtures under `tests/fixtures/contracts/schema-query` and `tests/*-cases.json`
are reviewed independent expectations; CI never rewrites them.

## Shared toolkit source dependency

[contracts/toolkit.lock.json](contracts/toolkit.lock.json) records the exact
toolkit release and source commit; [go.mod](go.mod) pins its immutable module
version (`v0.0.1-alpha.2`). The vendored packages are `source`, `yamlview`,
`yamlvalue`, `schemaquery`, `edit`, `index`, and `workspace`. This pin does not
follow toolkit `main`.

[contracts/toolkit-design-6.md](contracts/toolkit-design-6.md) is the
byte-identical API contract for that pin. Its hashes, implementation identity,
and source inventory are checked through `toolkit.lock.json`,
`toolkit-snapshot.json`, and `vendor-toolkit-sources.json`. Preserve it when
editing prose documentation; it is a build input.

Treat an upgrade as six separate gates:

1. Compare the candidate contract with the adopted snapshot and describe the
   consumer benefit and changed cancellation, ownership, budget, or edit behavior.
2. Pin the toolkit implementation to a full source SHA and immutable module
   version. Preserve the previous consumer SHA and its locks/vendor so the old
   combination remains rebuildable.
3. Validate that library against fixed downstream source SHAs, recording any
   temporary module substitution. This proves compatibility with those inputs;
   it does not mean a consumer has adopted the library.
4. In the consumer candidate, update the Go dependency, byte-identical contract,
   lock, source snapshot, and provenance together. With `GOWORK=off` and no local
   `replace`, run `go mod vendor`, then `go run -mod=vendor ./tools/devtool vendor-c`
   to restore native parser sources and check them against the snapshot. Include
   `go.sum`, vendor content, and license/provenance records in the same adoption
   change. Derive the runtime source digest, file inventory, and contract digest
   from the fixed provider snapshot. For the consumer's `zipSHA256`, run
   `GOWORK=off go mod download -json <module>@<immutable-version>` and hash the
   exact file named by its `Zip` field with `sha256sum`.
5. From an independent checkout, build and run the actual product CLI/LSP with
   `GOWORK=off` and `-mod=vendor`. Run the Go owner and E2E suites and retain
   input/binary identities, commands, and `report.json`.
6. Record consumer adoption only when its source records the verified pin.
   Validate the selected native/adapter package on actual hosts and release them
   independently through the existing distribution gates and authorization.

Report **fixed-consumer compatibility**, **consumer candidate passed**,
**consumer adopted**, and **released** separately. The
[ownership table](docs/architecture.md#shared-toolkit-boundary) identifies the
behavior retained in this repository.

## Catalog maintenance

The offline catalog is generated from pinned upstream release commits and
content hashes. Its automatic window covers the latest two stable majors at the
recorded collection cutoff. Follow
[version collection and acceptance](docs/multi-version-support.md#updating-the-catalog)
to normalize, verify, and rebuild a changed catalog. Schema changes invalidate
existing verification markers.

## Zed adapter

The Rust/WASM Zed adapter, extension manifest, snippets, installers, and
extension CI live in the separate
[`lazysnail1024/zed-argocd`](https://github.com/lazysnail1024/zed-argocd)
repository. Its `native-server-version` pins a published release from
`lazysnail1024/argocd-lsp`.

## Release maintenance

Root `VERSION` and `docs/native-release-notes.md` control the native release.
The Zed adapter is released independently from `lazysnail1024/zed-argocd`.
Validate a clean native source identity with:

```sh
go run -mod=vendor ./tools/devtool release-version --source-commit "$(git rev-parse HEAD)"
```

Merging a changed `VERSION` file starts the release workflow. Matching tags and
manual runs are also supported. Tags and releases are created only after all
five native hosts pass acceptance; existing published releases and drafts are
never replaced. See [release automation](docs/distribution.md#release-automation).
