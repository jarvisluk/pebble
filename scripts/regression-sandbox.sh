#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
SEED_PY="$SCRIPT_DIR/regression_seed.py"

usage() {
  cat <<'EOF' >&2
Usage:
  scripts/regression-sandbox.sh start [options]
    --preset=chat|settings|stage|full   Fixture preset (default: full)
    --bin=<path>                        Path to pebble binary (default: bin/pebble)
    --web-dir=<dir>                     Optional PEBBLE_WEB_DIST_DIR override
    --dir=<tmp-dir>                     Isolated sandbox directory (default: mktemp)
    --port=<free-port>                  Loopback port (never 3789; default: auto free port)
    --token=<tok>                       API token (default: random ephemeral token; empty disables auth)
    --no-token                          Disable API token auth (loopback only)
    --json                              Output sandbox metadata as JSON

  scripts/regression-sandbox.sh stop <dir>
  scripts/regression-sandbox.sh status <dir>
EOF
}

resolve_abs_path() {
  python3 -c 'import os,sys; print(os.path.abspath(sys.argv[1]))' "$1"
}

find_default_bin() {
  if [ -x "$REPO_ROOT/bin/pebble" ]; then
    echo "$REPO_ROOT/bin/pebble"
    return 0
  fi
  local main_wt=""
  if command -v git >/dev/null 2>&1; then
    main_wt="$(git -C "$REPO_ROOT" worktree list --porcelain 2>/dev/null | awk '/^worktree /{print substr($0, 10); exit}' || true)"
  fi
  if [ -n "$main_wt" ] && [ -x "$main_wt/bin/pebble" ]; then
    echo "$main_wt/bin/pebble"
    return 0
  fi
  return 1
}

is_pid_alive() {
  local pid="$1"
  [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null
}

is_sandbox_pid() {
  local pid="$1"
  local sandbox_dir="$2"
  local recorded_dir="${3:-}"
  [ -n "$pid" ] && [[ "$pid" =~ ^[0-9]+$ ]] || return 1
  is_pid_alive "$pid" || return 1
  local cmdline=""
  cmdline="$(ps -ww -p "$pid" -o command= 2>/dev/null || ps -ww -p "$pid" -o args= 2>/dev/null || true)"
  [ -n "$cmdline" ] || return 1
  python3 - "$cmdline" "$sandbox_dir" "$recorded_dir" <<'PY'
import os, sys
cmdline, sdir, rec_dir = sys.argv[1], sys.argv[2], sys.argv[3]
real_sdir = os.path.realpath(sdir)
candidates = {os.path.abspath(sdir), real_sdir}
if rec_dir and os.path.realpath(rec_dir) == real_sdir:
    candidates.add(os.path.abspath(rec_dir))
for d in candidates:
    if os.path.join(d, "config", "bots.json") in cmdline:
        sys.exit(0)
sys.exit(1)
PY
}

wait_pid_exit() {
  local pid="$1"
  local max_tenths="${2:-50}"
  local i=0
  while [ "$i" -lt "$max_tenths" ]; do
    if ! is_pid_alive "$pid"; then
      return 0
    fi
    sleep 0.1
    i=$((i + 1))
  done
  return 1
}

cmd_start() {
  local preset="full"
  local bin_path=""
  local web_dir="${PEBBLE_WEB_DIST_DIR:-}"
  local sandbox_dir=""
  local port=""
  local token=""
  local token_set=0
  local no_token=0
  local out_json=0
  local created_dir=0

  while [ "$#" -gt 0 ]; do
    case "$1" in
      --preset=*) preset="${1#*=}" ;;
      --preset) shift; preset="${1:-}" ;;
      --bin=*) bin_path="${1#*=}" ;;
      --bin) shift; bin_path="${1:-}" ;;
      --web-dir=*) web_dir="${1#*=}" ;;
      --web-dir) shift; web_dir="${1:-}" ;;
      --dir=*) sandbox_dir="${1#*=}" ;;
      --dir) shift; sandbox_dir="${1:-}" ;;
      --port=*) port="${1#*=}" ;;
      --port) shift; port="${1:-}" ;;
      --token=*) token="${1#*=}"; token_set=1 ;;
      --token) shift; token="${1:-}"; token_set=1 ;;
      --no-token) no_token=1; token=""; token_set=1 ;;
      --json) out_json=1 ;;
      -h|--help) usage; exit 0 ;;
      *) echo "ERROR: unknown start option: $1" >&2; usage; exit 2 ;;
    esac
    shift
  done

  if [ -z "$bin_path" ]; then
    if ! bin_path="$(find_default_bin)"; then
      echo "ERROR: pebble binary not found. Run 'make build' or pass --bin=<path>." >&2
      exit 1
    fi
  fi
  bin_path="$(resolve_abs_path "$bin_path")"
  if [ ! -x "$bin_path" ]; then
    echo "ERROR: pebble binary is not executable: $bin_path" >&2
    exit 1
  fi

  if [ -n "$web_dir" ]; then
    web_dir="$(resolve_abs_path "$web_dir")"
    if [ ! -d "$web_dir" ]; then
      echo "ERROR: --web-dir does not exist: $web_dir" >&2
      exit 1
    fi
  fi

  if [ -n "$port" ]; then
    if ! [[ "$port" =~ ^[0-9]+$ ]] || [ "$port" -eq 3789 ] || [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
      echo "ERROR: invalid --port '$port' (must be 1..65535 and never 3789)" >&2
      exit 1
    fi
  else
    port="$(python3 "$SEED_PY" free-port --host 127.0.0.1)"
  fi

  if [ "$no_token" -eq 0 ] && [ "$token_set" -eq 0 ]; then
    token="$(python3 "$SEED_PY" gen-token --prefix regress_)"
  fi

  if [ -z "$sandbox_dir" ]; then
    sandbox_dir="$(mktemp -d "${TMPDIR:-/tmp}/pebble-regress-XXXXXX")"
    created_dir=1
  else
    mkdir -p "$sandbox_dir"
  fi
  sandbox_dir="$(resolve_abs_path "$sandbox_dir")"

  # Refuse to touch repository roots or real runtime directories.
  if [ "$sandbox_dir" = "$REPO_ROOT" ] || [ -e "$sandbox_dir/.git" ] || [ -e "$sandbox_dir/go.mod" ]; then
    echo "ERROR: refusing to run regression sandbox inside repository directory: $sandbox_dir" >&2
    exit 1
  fi

  # Seed isolated config, workspaces, SQLite state DB, and messages.
  python3 "$SEED_PY" seed \
    --dir "$sandbox_dir" \
    --port "$port" \
    --preset "$preset" \
    --token "$token" >/dev/null

  local log_file="$sandbox_dir/sandbox.log"
  local pid_file="$sandbox_dir/sandbox.pid"
  local meta_file="$sandbox_dir/sandbox.json"
  local url="http://127.0.0.1:${port}"

  # Start pebble serve in strict isolation from host env/cwd.
  (
    cd "$sandbox_dir"
    unset PEBBLE_API_TOKEN BOT_HUB_API_TOKEN PEBBLE_HUB_URL BOT_HUB_URL PEBBLE_CONFIG BOT_HUB_CONFIG
    if [ -n "$web_dir" ]; then
      export PEBBLE_WEB_DIST_DIR="$web_dir"
    else
      unset PEBBLE_WEB_DIST_DIR
    fi
    exec "$bin_path" serve -config "$sandbox_dir/config/bots.json" >"$log_file" 2>&1 </dev/null
  ) &
  local pid=$!
  echo "$pid" > "$pid_file"

  # Wait up to 15 seconds for /healthz.
  local ready=0
  local attempt=0
  while [ "$attempt" -lt 75 ]; do
    if ! is_pid_alive "$pid"; then
      echo "ERROR: pebble sandbox process (pid $pid) exited prematurely" >&2
      if [ -f "$log_file" ]; then
        echo "--- sandbox.log ---" >&2
        tail -n 40 "$log_file" >&2 || true
      fi
      if [ "$created_dir" -eq 1 ]; then
        rm -rf "$sandbox_dir"
      fi
      exit 1
    fi
    if curl -fsS --max-time 1 "${url}/healthz" >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 0.2
    attempt=$((attempt + 1))
  done

  if [ "$ready" -ne 1 ]; then
    echo "ERROR: pebble sandbox timed out waiting for ${url}/healthz (15s)" >&2
    if [ -f "$log_file" ]; then
      echo "--- sandbox.log ---" >&2
      tail -n 40 "$log_file" >&2 || true
    fi
    if is_sandbox_pid "$pid" "$sandbox_dir"; then
      kill -TERM "$pid" 2>/dev/null || true
      wait_pid_exit "$pid" 30 || {
        if is_sandbox_pid "$pid" "$sandbox_dir"; then
          kill -KILL "$pid" 2>/dev/null || true
        fi
      }
    fi
    if [ "$created_dir" -eq 1 ]; then
      rm -rf "$sandbox_dir"
    fi
    exit 1
  fi

  python3 - "$meta_file" "$url" "$port" "$token" "$sandbox_dir" "$pid" "$preset" "$bin_path" "$web_dir" <<'PY'
import json, os, sys
meta_path, url, port, token, sdir, pid, preset, bin_path, web_dir = sys.argv[1:]
payload = {
    "url": url,
    "host": "127.0.0.1",
    "port": int(port),
    "token": token,
    "dir": sdir,
    "pid": int(pid),
    "preset": preset,
    "bin": bin_path,
    "webDir": web_dir,
}
data = (json.dumps(payload, indent=2) + "\n").encode("utf-8")
tmp_path = f"{meta_path}.tmp.{os.getpid()}"
fd = os.open(tmp_path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
try:
    os.chmod(fd, 0o600)
    with os.fdopen(fd, "wb") as f:
        f.write(data)
    os.replace(tmp_path, meta_path)
except Exception:
    try:
        os.unlink(tmp_path)
    except OSError:
        pass
    raise
PY

  if [ "$out_json" -eq 1 ]; then
    cat "$meta_file"
  else
    python3 - "$meta_file" <<'PY'
import json, shlex, sys
from pathlib import Path
d = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
print(f"export PEBBLE_SANDBOX_URL={shlex.quote(d['url'])}")
print(f"export PEBBLE_SANDBOX_PORT={shlex.quote(str(d['port']))}")
print(f"export PEBBLE_SANDBOX_TOKEN={shlex.quote(d['token'])}")
print(f"export PEBBLE_SANDBOX_DIR={shlex.quote(d['dir'])}")
print(f"export PEBBLE_SANDBOX_PID={shlex.quote(str(d['pid']))}")
PY
  fi
}

cmd_stop() {
  local raw_dir="${1:-}"
  if [ -z "$raw_dir" ]; then
    echo "ERROR: stop requires <sandbox-dir>" >&2
    usage
    exit 2
  fi
  if [ ! -d "$raw_dir" ]; then
    echo "sandbox directory already removed: $raw_dir" >&2
    exit 0
  fi

  local sandbox_dir
  sandbox_dir="$(resolve_abs_path "$raw_dir")"

  # Safety check: refuse to delete any directory that does not look like a sandbox.
  if [ "$sandbox_dir" = "$REPO_ROOT" ] || [ -e "$sandbox_dir/.git" ] || [ -e "$sandbox_dir/go.mod" ]; then
    echo "ERROR: refusing to stop/remove repository directory: $sandbox_dir" >&2
    exit 1
  fi
  if [ ! -f "$sandbox_dir/sandbox.pid" ] && [ ! -f "$sandbox_dir/sandbox.json" ]; then
    echo "ERROR: directory does not contain sandbox.pid or sandbox.json: $sandbox_dir" >&2
    exit 1
  fi

  local pid=""
  local port=""
  local meta_dir=""
  if [ -f "$sandbox_dir/sandbox.pid" ]; then
    pid="$(tr -d '[:space:]' < "$sandbox_dir/sandbox.pid" || true)"
  fi
  if [ -f "$sandbox_dir/sandbox.json" ]; then
    local meta_pid="" meta_port="" meta_sdir=""
    {
      IFS= read -r meta_pid || true
      IFS= read -r meta_port || true
      IFS= read -r meta_sdir || true
    } < <(python3 - "$sandbox_dir/sandbox.json" <<'PY'
import json, sys
from pathlib import Path
try:
    d = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
    print(d.get("pid", ""))
    print(d.get("port", ""))
    print(d.get("dir", ""))
except Exception:
    print("")
    print("")
    print("")
PY
    )
    if [ -z "$pid" ]; then pid="$meta_pid"; fi
    port="$meta_port"
    meta_dir="$meta_sdir"
  fi

  if [ -n "$pid" ] && [[ "$pid" =~ ^[0-9]+$ ]]; then
    if is_sandbox_pid "$pid" "$sandbox_dir" "$meta_dir"; then
      kill -TERM "$pid" 2>/dev/null || true
      if ! wait_pid_exit "$pid" 50; then
        if is_sandbox_pid "$pid" "$sandbox_dir" "$meta_dir"; then
          kill -KILL "$pid" 2>/dev/null || true
          wait_pid_exit "$pid" 20 || true
        fi
      fi
    elif is_pid_alive "$pid"; then
      echo "WARN: refusing to kill pid $pid (command does not match sandbox $sandbox_dir)" >&2
    fi
  fi

  if [ -n "$port" ] && [[ "$port" =~ ^[0-9]+$ ]] && [ "$port" -ne 3789 ]; then
    python3 "$SEED_PY" wait-port-free --host 127.0.0.1 --port "$port" --timeout 5.0 || true
  fi

  rm -rf "$sandbox_dir"
}

cmd_status() {
  local raw_dir="${1:-}"
  if [ -z "$raw_dir" ] || [ ! -f "$raw_dir/sandbox.json" ]; then
    echo "ERROR: sandbox.json not found in '${raw_dir}'" >&2
    exit 1
  fi
  local sandbox_dir
  sandbox_dir="$(resolve_abs_path "$raw_dir")"
  local pid=""
  if [ -f "$sandbox_dir/sandbox.pid" ]; then
    pid="$(tr -d '[:space:]' < "$sandbox_dir/sandbox.pid" || true)"
  fi
  if is_sandbox_pid "$pid" "$sandbox_dir"; then
    cat "$sandbox_dir/sandbox.json"
    exit 0
  fi
  echo "ERROR: sandbox pid '${pid}' is not running" >&2
  exit 1
}

main() {
  local subcmd="${1:-}"
  if [ -z "$subcmd" ]; then
    usage
    exit 2
  fi
  shift
  case "$subcmd" in
    start) cmd_start "$@" ;;
    stop) cmd_stop "$@" ;;
    status) cmd_status "$@" ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ERROR: unknown subcommand: $subcmd" >&2; usage; exit 2 ;;
  esac
}

main "$@"
