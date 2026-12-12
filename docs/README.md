# Documentation

Installation and release instructions describe published artifacts. Development instructions apply to the checked-out source; a published binary may not include later source changes.

| Topic | Documentation |
| --- | --- |
| Product overview, capabilities and CLI commands | [Project README](../README.md) |
| Build, lint and run tests | [Development](../DEVELOPMENT.md) |
| Opt-in actual-work counters, queue/cancellation timing and performance gates | [Performance measurement](performance.md) |
| Automatic targets, explicit configuration and reference policy | [Configuration](configuration.md) |
| Bundled version catalog, schema behavior and compatibility limits | [Version support](multi-version-support.md) |
| Native server and Zed adapter installation, release and rollback | [Distribution](distribution.md) |
| Zed multi-root workspaces | [Zed workspaces](zed-workspaces.md) |
| Shared toolkit API for the pinned dependency | [Toolkit contract](../contracts/toolkit-design-8.md) |
| Native TLA+ formal specifications and verification suite | [Formal verification](formal-verification.md) |
| Observing loaded bytes and behavior in an actual Zed session | [Host acceptance in zed-argocd](https://github.com/lazysnail1024/zed-argocd/blob/main/tests/HOST_ACCEPTANCE.md) |

[Native release notes](native-release-notes.md) supply the native release workflow body; Zed adapter release notes live in [`lazysnail1024/zed-argocd`](https://github.com/lazysnail1024/zed-argocd/blob/main/release-notes.md).
