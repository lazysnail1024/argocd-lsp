# Development

Requires the exact Go version in [go.mod](go.mod) and a native C compiler (`GOWORK=off`, `CGO_ENABLED=1`, `GOTOOLCHAIN=local`). Dependencies resolve via `go.mod`/`go.sum` with `-mod=readonly`; no sibling checkout, Python, or Rust toolchain is required.

## Build, lint, and test

```sh
go mod download && go mod verify
go build -mod=readonly -o build/argocd-ls ./cmd/argocd-ls
go vet -mod=readonly ./cmd/... ./internal/... ./tools/... ./tests/...
go run -mod=readonly ./tools/devtool lint-repo
go run -mod=readonly ./tools/devtool compat-metadata --check
go test -mod=readonly -count=1 ./internal/assets ./internal/analysis ./internal/applog ./internal/cli ./tools/...
go test -mod=readonly -race -count=1 ./internal/lsp ./internal/workspace
ARGOCD_E2E_REPORT=artifacts/e2e/report.json go test -mod=readonly -v -count=1 ./tests/e2e/...
```

## Real Helm 3/4 and packaging E2E

```sh
go run -mod=readonly ./tools/devtool install-helm --major 3 --output artifacts/helm3
go run -mod=readonly ./tools/devtool install-helm --major 4 --output artifacts/helm4
ARGOCD_TEST_HELM3="$PWD/artifacts/helm3/helm" \
ARGOCD_TEST_HELM4="$PWD/artifacts/helm4/helm" \
ARGOCD_TEST_HELM_REQUIRED=1 \
ARGOCD_TEST_PACKAGING=1 \
ARGOCD_E2E_REPORT="$PWD/artifacts/e2e/report.json" \
  go test -mod=readonly -v -count=1 -timeout 15m ./tests/e2e/...
```

## Release identity and contracts

- Release version check: `go run -mod=readonly ./tools/devtool release-version --source-commit "$(git rev-parse HEAD)"`
- Hash-locked toolkit dependency contract: [contracts/toolkit.lock.json](contracts/toolkit.lock.json) and [contracts/toolkit-design-8.md](contracts/toolkit-design-8.md) (verified by `devtool lint-repo`).
- CI workflows: [.github/workflows/native.yml](.github/workflows/native.yml) and [.github/workflows/release.yml](.github/workflows/release.yml).
- Standalone Zed adapter: [`lazysnail1024/zed-argocd`](https://github.com/lazysnail1024/zed-argocd).
