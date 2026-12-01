#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
spec="$script_dir/EpicLifecycle.tla"
cfg="${1:-$script_dir/EpicLifecycle.cfg}"

if [ ! -f "$cfg" ] && [ -f "$script_dir/$cfg" ]; then
	cfg="$script_dir/$cfg"
fi
if [ ! -f "$cfg" ]; then
	printf 'error: TLC config not found: %s\n' "$cfg" >&2
	exit 2
fi
cfg="$(cd -P -- "$(dirname -- "$cfg")" && pwd -P)/$(basename -- "$cfg")"

resolve_java() {
	if [ -n "${JAVA_BIN:-}" ] && [ -x "$JAVA_BIN" ]; then
		printf '%s\n' "$JAVA_BIN"
		return 0
	fi
	if command -v java >/dev/null 2>&1 && java -version >/dev/null 2>&1; then
		command -v java
		return 0
	fi
	for cand in \
		"$HOME/.sdkman/candidates/java/current/bin/java" \
		"/opt/homebrew/opt/openjdk/bin/java" \
		"$HOME/.local/share/mise/installs/java/temurin-latest/bin/java"; do
		if [ -x "$cand" ] && "$cand" -version >/dev/null 2>&1; then
			printf '%s\n' "$cand"
			return 0
		fi
	done
	return 1
}

is_real_jar() {
	local p="$1"
	[ -f "$p" ] || return 1
	# Guard against mise shims symlinked to the mise executable instead of a JAR.
	if [ -L "$p" ]; then
		local target
		target="$(readlink "$p" 2>/dev/null || true)"
		case "$target" in
			*/mise|mise) return 1 ;;
		esac
	fi
	# ZIP/JAR files start with PK (0x50 0x4b).
	[ "$(LC_ALL=C head -c 2 "$p" 2>/dev/null || true)" = "PK" ]
}

resolve_tla2tools() {
	if [ -n "${TLA2TOOLS_JAR:-}" ] && is_real_jar "$TLA2TOOLS_JAR"; then
		printf '%s\n' "$TLA2TOOLS_JAR"
		return 0
	fi
	for cand in \
		"$HOME/.local/share/mise/installs/http-tla2tools/latest/tla2tools.jar" \
		"$HOME/.local/share/mise/shims/tla2tools.jar" \
		"/opt/homebrew/opt/tlaplus/libexec/tla2tools.jar"; do
		if is_real_jar "$cand"; then
			printf '%s\n' "$cand"
			return 0
		fi
	done
	return 1
}

java_bin="$(resolve_java)" || {
	printf 'error: no usable Java runtime found (set JAVA_BIN or install OpenJDK)\n' >&2
	exit 2
}

jar_path="$(resolve_tla2tools)" || {
	printf 'error: tla2tools.jar not found (set TLA2TOOLS_JAR or install TLA+ tools)\n' >&2
	exit 2
}

tmpdir="$(mktemp -d)"
trap 'rm -rf "$tmpdir"' EXIT

cfg_base="$(basename -- "$cfg" .cfg)"
java_tmp="$tmpdir/tmp_${cfg_base}"
mkdir -p "$java_tmp"

out_file="$tmpdir/tlc.out"
cp "$spec" "$tmpdir/EpicLifecycle.tla"
cp "$cfg" "$tmpdir/run.cfg"

# OffHeapDiskFPSet avoids an ArithmeticException in MSBDiskFPSet's fingerprint
# collision estimate on JetBrains Runtime 21 x86_64 under Rosetta while keeping
# full TLC safety and deadlock checking identical across all JVMs.
# -Djava.io.tmpdir isolates each invocation's extracted TLA+ standard modules
# so concurrent TLC runs never collide in /tmp.
set +e
(
	cd "$tmpdir"
	"$java_bin" \
		-XX:+UseParallelGC \
		-Djava.io.tmpdir="$java_tmp" \
		-Dtlc2.tool.fp.FPSet.impl=tlc2.tool.fp.OffHeapDiskFPSet \
		-cp "$jar_path" \
		tlc2.TLC \
		-workers "${TLC_WORKERS:-4}" \
		-metadir "$tmpdir/meta" \
		-cleanup \
		-config "$tmpdir/run.cfg" \
		"$tmpdir/EpicLifecycle.tla"
) >"$out_file" 2>&1
rc=$?
set -e

cat "$out_file"

if [ "$rc" -ne 0 ]; then
	exit "$rc"
fi

if grep -Eq '^(Error:|Invariant .* is violated|Temporal properties were violated|Deadlock reached)' "$out_file"; then
	exit 1
fi

if ! grep -Fq 'Model checking completed. No error has been found.' "$out_file"; then
	printf 'error: TLC exited 0 without reporting clean completion\n' >&2
	exit 1
fi
