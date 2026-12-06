#!/usr/bin/env sh
set -eu

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PAYLOAD="$(cat || true)"

# Only run on normal turn completion and never loop after a forced continuation.
SHOULD_RUN="$(printf '%s' "$PAYLOAD" | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    print("0")
    raise SystemExit(0)
if d.get("terminationReason", "NO_TOOL_CALL") != "NO_TOOL_CALL" or d.get("continuationActive"):
    print("0")
else:
    print("1")
' 2>/dev/null || echo 0)"

if [ "$SHOULD_RUN" != "1" ]; then
  printf '{}\n'
  exit 0
fi

emit_continue() {
  printf '%s' "$1" | python3 -c '
import json, sys
msg = sys.stdin.read().strip()
print(json.dumps({"decision": "continue", "reason": msg}))
'
}

if [ -z "$(git -C "$REPO_ROOT" status --porcelain 2>/dev/null || true)" ]; then
  printf '{}\n'
  exit 0
fi

GO_BIN=""
WANT_GO="$(awk '$1=="go"{print $2; exit}' "$REPO_ROOT/go.mod" 2>/dev/null || true)"
if [ -n "${GO:-}" ] && [ -x "${GO}" ]; then
  GO_BIN="${GO}"
elif [ -n "$WANT_GO" ] && [ -x "$REPO_ROOT/../.cache/toolchains/go${WANT_GO}/bin/go" ]; then
  export GOROOT="$(cd "$REPO_ROOT/../.cache/toolchains/go${WANT_GO}" && pwd)"
  export PATH="$GOROOT/bin:$PATH"
  GO_BIN="$GOROOT/bin/go"
elif [ -n "${GOROOT:-}" ] && [ -x "${GOROOT}/bin/go" ]; then
  GO_BIN="${GOROOT}/bin/go"
elif command -v go >/dev/null 2>&1; then
  GO_BIN="$(command -v go)"
fi
if [ -z "$GO_BIN" ]; then
  printf '{}\n'
  exit 0
fi
export GOWORK=off GOTOOLCHAIN=local

if OUT="$(cd "$REPO_ROOT" && "$GO_BIN" run -mod=readonly ./tools/devtool lint-repo 2>&1)"; then
  printf '{}\n'
else
  emit_continue "Automatic lint-repo check failed in argocd-lsp:
$OUT

Please fix these lint-repo issues before finishing."
fi
