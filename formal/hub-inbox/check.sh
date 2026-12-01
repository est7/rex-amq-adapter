#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

resolve_java() {
  if [[ -n "${JAVA_BIN:-}" ]]; then
    if "$JAVA_BIN" -version >/dev/null 2>&1; then
      printf '%s\n' "$JAVA_BIN"
      return 0
    fi
    echo "error: JAVA_BIN='$JAVA_BIN' is not executable or failed java -version" >&2
    return 1
  fi
  if command -v java >/dev/null 2>&1 && java -version >/dev/null 2>&1; then
    command -v java
    return 0
  fi
  local candidate
  for candidate in \
    "$HOME/.sdkman/candidates/java/current/bin/java" \
    "/opt/homebrew/opt/openjdk/bin/java"; do
    if [[ -x "$candidate" ]] && "$candidate" -version >/dev/null 2>&1; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  echo "error: no working Java runtime found (set JAVA_BIN or install OpenJDK)" >&2
  return 1
}

is_jar() {
  [[ -f "$1" ]] && [[ "$(head -c 2 "$1" 2>/dev/null || true)" == "PK" ]]
}

resolve_tla2tools() {
  if [[ -n "${TLA2TOOLS_JAR:-}" ]]; then
    if is_jar "$TLA2TOOLS_JAR"; then
      printf '%s\n' "$TLA2TOOLS_JAR"
      return 0
    fi
    echo "error: TLA2TOOLS_JAR='$TLA2TOOLS_JAR' does not exist or is not a JAR archive" >&2
    return 1
  fi
  local candidate
  for candidate in \
    "$HOME/.local/share/mise/installs/http-tla2tools/latest/tla2tools.jar" \
    "$HOME/.local/share/mise/shims/tla2tools.jar" \
    "/opt/homebrew/opt/tlaplus/libexec/tla2tools.jar"; do
    if is_jar "$candidate"; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  echo "error: tla2tools.jar not found (set TLA2TOOLS_JAR or install tla2tools)" >&2
  return 1
}

JAVA_CMD="$(resolve_java)"
TLC_JAR="$(resolve_tla2tools)"

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

run_tlc() {
  local label="$1"
  local spec="$2"
  local cfg="$3"
  local run_meta="$tmpdir/${label}"
  local out_file="$tmpdir/${label}.out"
  mkdir -p "$run_meta"

  echo "==> Checking ${label} (${spec} / ${cfg})"
  set +e
  "$JAVA_CMD" -XX:+UseParallelGC -cp "$TLC_JAR" tlc2.TLC \
    -workers auto \
    -metadir "$run_meta" \
    -cleanup \
    -config "$SCRIPT_DIR/$cfg" \
    "$SCRIPT_DIR/$spec" >"$out_file" 2>&1
  local rc=$?
  set -e

  if [[ $rc -ne 0 ]] || grep -Eq '(^Error:|Invariant .* is violated|Temporal properties were violated|Deadlock reached|TLC threw an unexpected exception)' "$out_file"; then
    echo "FAIL: ${label} (exit=${rc})" >&2
    cat "$out_file" >&2
    return 1
  fi

  grep -E '(Model checking completed|states generated|Finished in)' "$out_file" || true
  echo "PASS: ${label}"
  return 0
}

failures=0

run_tlc "hub-inbox-narrator-intact" "HubInboxRelay.tla" "HubInboxRelay.cfg" || failures=$((failures + 1))
run_tlc "hub-inbox-operator-intact" "HubInboxRelay.tla" "HubInboxRelayOperator.cfg" || failures=$((failures + 1))
run_tlc "hub-inbox-narrator-sidecar-fault" "HubInboxRelay.tla" "HubInboxRelaySidecarFault.cfg" || failures=$((failures + 1))
run_tlc "hub-inbox-operator-sidecar-fault" "HubInboxRelay.tla" "HubInboxRelayOperatorSidecarFault.cfg" || failures=$((failures + 1))
run_tlc "personal-failover" "PersonalFailover.tla" "PersonalFailover.cfg" || failures=$((failures + 1))

if [[ $failures -ne 0 ]]; then
  echo "hub-inbox formal check FAILED: ${failures} configuration(s) violated properties (see formal/hub-inbox/FINDINGS.md)." >&2
  exit 1
fi

echo "hub-inbox formal check PASSED: all 5 configurations verified cleanly."
