# Lessons enforced by the current implementation

This document retains problem, cause, correction and regression knowledge.
It does not track PR progress, temporary audit results or CI run status.

## Large parent workspaces must preserve current-document service

- **Problem:** Acquisition can remain incomplete while editing one file beneath
  a parent containing many repositories.
- **Cause:** Complete workspace acquisition as a prerequisite for foreground
  answers couples editing latency to unrelated files.
- **Correction:** Independent document analysis, prioritized resumable discovery,
  compact facts and bounded foreground workers. Partial discovery remains visible
  and cannot establish missing-reference or edit safety.
- **Regression:** [lsp_lifecycle_workspace_test.go](../tests/e2e/lsp_lifecycle_workspace_test.go),
  [render_process_packaging_test.go](../tests/e2e/render_process_packaging_test.go), and
  [incremental_test.go](../internal/lsp/incremental_test.go).

## Stale work must not restore superseded state

- **Problem:** Reads, edits, root recreation and analysis finish in a different
  order from the events that requested them.
- **Cause:** A URI or successful worker completion alone is not input authority;
  its text, configuration or ownership may already have changed.
- **Correction:** Document/read tickets, fact revisions, configuration events,
  scope generations and delivery proofs fence results. Queue completion releases
  a reservation without authorizing publication.
- **Regression:** [lsp_lifecycle_workspace_test.go](../tests/e2e/lsp_lifecycle_workspace_test.go) and
  [incremental_test.go](../internal/lsp/incremental_test.go).

## Partial-state tests must establish the intended batch boundary

- **Problem:** The configuration-pin regression can reach `Ready` without
  observing the intended earlier application publication.
- **Cause:** Final domain work is queued from a Go map. File counts alone do not
  determine which batch contains the application, and the time slice can also
  change a batch's size.
- **Correction:** After discovery and reads finish, verify that the real final
  domain queue exceeds one batch and already contains the application. Promote
  that existing job through the queue's normal priority API before advancing.
  Keep the assertions that pin actions are absent while work remains and that
  the completed root offers exactly the expected edit for both URI spellings.
- **Regression:** `TestConfigPinWaitsForRootReady` in
  [incremental_test.go](../internal/lsp/incremental_test.go), included in the
  Linux consumer lane's `go test -race` step.

## A candidate is not a unique project binding

- **Problem:** Identical AppProject names can exist in several namespaces, and
  unfinished discovery cannot establish the complete candidate set.
- **Cause:** One name match is insufficient evidence for policy, references or
  cross-file rename.
- **Correction:** Unconfigured navigation returns namespace-labelled candidates.
  Authority requires an explicit control-plane namespace; project rename also
  requires a complete closed scope and versioned affected buffers.
- **Regression:** [lsp_navigation_editing_test.go](../tests/e2e/lsp_navigation_editing_test.go).

## Effective YAML values need exact editable origins

- **Problem:** Aliases, merges, malformed input and templates can expose a value
  without a unique safe source replacement.
- **Cause:** Value equality does not establish a physical span; a text replacement
  can change other consumers or introduce new errors.
- **Correction:** Preserve origin classes, restrict edits to eligible exact spans,
  simulate changes and revalidate client versions. Static Helm-source navigation
  offers no semantic edits.
- **Regression:** [schema_projection_test.go](../tests/e2e/schema_projection_test.go) and
  [catalog_domain_test.go](../tests/e2e/catalog_domain_test.go).

## Renderer checks need actual tools and process boundaries

- **Problem:** Chart discovery, unsaved buffers and selected-file scope affect the
  actual rendered input; a successful subprocess does not prove correct cleanup.
- **Cause:** Mock output and broad success checks omit acquisition, tool-version
  compatibility, descendants and generated paths.
- **Correction:** Explicit rendering, saved-buffer checks, bounded acquisition and
  process/output handling, plus checksum-pinned Helm 3 and 4 consumers.
- **Regression:** [render_process_packaging_test.go](../tests/e2e/render_process_packaging_test.go).

## Failure and green summaries need independent evidence

- **Problem:** Compiler errors, timeouts, partial case lists and stale reports can
  resemble successful fault detection or passing acceptance.
- **Cause:** A nonzero mutant exit or top-level `passed` flag omits the expected
  reason, complete observations and executed binary identity.
- **Correction:** Passing controls precede named faults. Gates check exact cases,
  assertions, raw observations, hashes and normal completion. Reused ordinary
  binaries are bound to the same workflow run and attempt by build receipts.
- **Regression:** [tools/devtool](../tools/devtool/) and [render_process_packaging_test.go](../tests/e2e/render_process_packaging_test.go).

## Packaging and file activation do not prove editor behavior

- **Problem:** Valid archives and filesystem installation can coexist with stale
  overrides, cache activation problems or a failing real editor session.
- **Cause:** Native, WASM, file-install and desktop boundaries execute different
  paths; an adapter upgrade does not replace an explicit `serverPath` executable.
- **Correction:** Independent versions, checked native pins, transactional cache
  activation and separate host evidence. Source pins, contract snapshots and
  native-parser provenance advance together.
- **Regression:** [adapter tests](https://github.com/lazysnail1024/zed-argocd/blob/main/tests/distribution.rs),
  [test_install.rs](https://github.com/lazysnail1024/zed-argocd/blob/main/examples/xtask/test_install.rs),
  [render_process_packaging_test.go](../tests/e2e/render_process_packaging_test.go) and the
  [real Zed procedure](https://github.com/lazysnail1024/zed-argocd/blob/main/tests/HOST_ACCEPTANCE.md).
