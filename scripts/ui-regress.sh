#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
SEED_PY="$SCRIPT_DIR/regression_seed.py"
SANDBOX_SH="$SCRIPT_DIR/regression-sandbox.sh"

usage() {
  cat <<'EOF' >&2
Usage:
  scripts/ui-regress.sh --out <dir> (--url <url> | --auto-sandbox) [options]

Options:
  --url <url>                Target isolated sandbox URL (must not use port 3789)
  --token <tok>              Optional API token (sent via /api/login on Web, deep link/env on native)
  --out <dir>                Output directory for captured PNG screenshots
  --targets <csv>            Comma-separated targets: web,macos,ios,ipad,android,wails
                             (default: web,macos,ios,ipad,android)
  --routes <csv>             Comma-separated routes (default: bot/assistant,settings/general)
  --themes <csv>             Comma-separated themes (default: dark,light)
  --lang <lang>              UI language (default: zh-CN)
  --gallery <md-path>        Output Markdown gallery path (default: <out>/ui_regression_gallery.md)
  --macos-app <path>         Path to macOS Pebble.app bundle (default: bin/Pebble.app)
  --wails-app <path>         Path to isolated Wails Pebble-wails.app bundle (for wails target)
  --ios-udid <udid>          Explicit iPhone simulator UDID (default: auto-detect booted)
  --ipad-udid <udid>         Explicit iPad simulator UDID (default: auto-detect booted)
  --android-serial <serial>  Explicit adb device serial (default: auto-detect online device)
  --auto-sandbox             Automatically start/stop scripts/regression-sandbox.sh
  --preset <name>            Sandbox preset when --auto-sandbox is set (default: full)
  --bin <path>               pebble binary path when --auto-sandbox is set
  --web-dir <dir>            PEBBLE_WEB_DIST_DIR override when --auto-sandbox is set
  --settle-ms <ms>           UI settle wait after each route navigation (default: 900)
EOF
}

resolve_abs_path() {
  python3 -c 'import os,sys; print(os.path.abspath(sys.argv[1]))' "$1"
}

find_cli() {
  local name="$1"
  local found=""
  found="$(command -v "$name" 2>/dev/null || true)"
  if [ -n "$found" ] && [ -x "$found" ]; then
    echo "$found"
    return 0
  fi
  for cand in "/opt/homebrew/bin/$name" "/usr/local/bin/$name" "$HOME/.nvm/versions/node"/*/bin/"$name"; do
    if [ -x "$cand" ]; then
      echo "$cand"
      return 0
    fi
  done
  return 1
}

find_adb() {
  local found=""
  found="$(command -v adb 2>/dev/null || true)"
  if [ -n "$found" ] && [ -x "$found" ]; then
    echo "$found"
    return 0
  fi
  local sdk="${ANDROID_HOME:-/opt/homebrew/share/android-commandlinetools}"
  if [ -x "$sdk/platform-tools/adb" ]; then
    echo "$sdk/platform-tools/adb"
    return 0
  fi
  if [ -x "$HOME/Library/Android/sdk/platform-tools/adb" ]; then
    echo "$HOME/Library/Android/sdk/platform-tools/adb"
    return 0
  fi
  return 1
}

sanitize_slug() {
  printf '%s' "$1" | tr '/?&=:' '_____' | tr -cd 'a-zA-Z0-9._-'
}

sleep_ms() {
  local ms="${1:-800}"
  python3 -c 'import sys,time; time.sleep(max(0.05, int(sys.argv[1])/1000.0))' "$ms"
}

write_target_result() {
  local out_json="$1"
  local target="$2"
  local status="$3"
  local reason="$4"
  local cleanup="$5"
  local captures_jsonl="$6"
  python3 - "$out_json" "$target" "$status" "$reason" "$cleanup" "$captures_jsonl" <<'PY'
import json, sys
from pathlib import Path
out_path, target, status, reason, cleanup, cap_file = sys.argv[1:]
captures = []
p = Path(cap_file)
if p.exists():
    for line in p.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if line:
            captures.append(json.loads(line))
payload = {
    "target": target,
    "status": status,
    "reason": reason,
    "cleanup": cleanup,
    "captures": captures,
}
Path(out_path).write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
PY
}

append_capture_record() {
  local captures_jsonl="$1"
  local route="$2"
  local theme="$3"
  local lang="$4"
  local viewport="$5"
  local png_path="$6"
  local check_json
  check_json="$(python3 "$SEED_PY" check-png "$png_path" 2>/dev/null || echo '{"valid":false,"bytes":0,"error":"check failed"}')"
  python3 - "$captures_jsonl" "$route" "$theme" "$lang" "$viewport" "$png_path" "$check_json" <<'PY'
import json, sys
from pathlib import Path
cap_file, route, theme, lang, viewport, png_path, check_raw = sys.argv[1:]
chk = json.loads(check_raw)
rec = {
    "route": route,
    "theme": theme,
    "lang": lang,
    "viewport": viewport,
    "path": str(Path(png_path).resolve()),
    "bytes": int(chk.get("bytes", 0)),
    "valid": bool(chk.get("valid", False)),
    "error": str(chk.get("error", "")),
}
with Path(cap_file).open("a", encoding="utf-8") as f:
    f.write(json.dumps(rec, ensure_ascii=False) + "\n")
PY
}

# --- Target Runners (each runs in its own isolated subshell in parallel) ---

run_target_web() {
  local result_json="$1"
  local captures_jsonl="$RUN_META_DIR/captures_web.jsonl"
  local browser_bin=""
  if ! browser_bin="$(find_cli agent-browser)"; then
    write_target_result "$result_json" "web" "skipped" "agent-browser not found in PATH" "none" "$captures_jsonl"
    return 0
  fi

  local session_id="pebble-ui-regress-$$-$(date +%s)"
  export AGENT_BROWSER_SESSION="$session_id"
  cleanup_web() {
    "$browser_bin" --session "$session_id" close >/dev/null 2>&1 || true
  }
  trap cleanup_web EXIT

  # Open base loopback URL (NEVER place auth token in URL or hash).
  if ! "$browser_bin" --session "$session_id" open "$URL" >/dev/null 2>&1; then
    write_target_result "$result_json" "web" "skipped" "agent-browser failed to open $URL" "closed browser session $session_id" "$captures_jsonl"
    return 0
  fi
  "$browser_bin" --session "$session_id" wait 600 >/dev/null 2>&1 || true

  # Authenticate via POST /api/login cookie when token is configured.
  if [ -n "$TOKEN" ]; then
    local login_js
    login_js="$(python3 -c 'import json,sys; tok=sys.argv[1]; print(f"(async()=>{{const r=await fetch(\"/api/login\",{{method:\"POST\",headers:{{\"Content-Type\":\"application/json\"}},body:JSON.stringify({{token:{json.dumps(tok)}}})}}); return r.ok;}})()")' "$TOKEN")"
    "$browser_bin" --session "$session_id" eval "$login_js" >/dev/null 2>&1 || true
    "$browser_bin" --session "$session_id" reload >/dev/null 2>&1 || true
    "$browser_bin" --session "$session_id" wait 600 >/dev/null 2>&1 || true
  fi

  local any_ok=0
  local any_fail=0
  local vp_spec
  for vp_spec in "wide:1440:900" "narrow:390:844"; do
    local vp_name="${vp_spec%%:*}"
    local rest="${vp_spec#*:}"
    local vp_w="${rest%%:*}"
    local vp_h="${rest#*:}"
    "$browser_bin" --session "$session_id" set viewport "$vp_w" "$vp_h" >/dev/null 2>&1 || true

    local theme route
    for theme in "${THEME_ARR[@]}"; do
      "$browser_bin" --session "$session_id" set media "$theme" >/dev/null 2>&1 || true
      for route in "${ROUTE_ARR[@]}"; do
        local hash_frag
        hash_frag="$(python3 "$SEED_PY" route-url --platform web --base-url "$URL" --route "$route" --theme "$theme" --lang "$LANG_CODE" --hash-only)"
        local nav_js
        nav_js="$(python3 -c 'import json,sys; print(f"window.location.hash = {json.dumps(sys.argv[1])};")' "$hash_frag")"
        "$browser_bin" --session "$session_id" eval "$nav_js" >/dev/null 2>&1 || true
        "$browser_bin" --session "$session_id" wait "$SETTLE_MS" >/dev/null 2>&1 || true

        local slug
        slug="$(sanitize_slug "$route")"
        local png_path="$OUT_DIR/web_${vp_name}_${slug}_${theme}.png"
        "$browser_bin" --session "$session_id" screenshot "$png_path" >/dev/null 2>&1 || true
        append_capture_record "$captures_jsonl" "$route" "$theme" "$LANG_CODE" "${vp_name} (${vp_w}x${vp_h})" "$png_path"
        if python3 "$SEED_PY" check-png "$png_path" >/dev/null 2>&1; then
          any_ok=1
        else
          any_fail=1
        fi
      done
    done
  done

  cleanup_web
  trap - EXIT
  local status="ok"
  local reason=""
  if [ "$any_ok" -eq 0 ]; then
    status="skipped"
    reason="Web capture produced no valid PNG files"
  elif [ "$any_fail" -eq 1 ]; then
    status="partial"
    reason="Some Web screenshots failed sanity check"
  fi
  write_target_result "$result_json" "web" "$status" "$reason" "closed browser session $session_id" "$captures_jsonl"
}

list_app_pids() {
  local exec_prefix="$1"
  ps -axo pid=,command= 2>/dev/null | awk -v pfx="$exec_prefix" 'index($0, pfx) > 0 {print $1}' | LC_ALL=C sort -u || true
}

list_sorted_window_ids() {
  local desktop_bin="$1"
  "$desktop_bin" list-windows --app Pebble 2>/dev/null | python3 "$SEED_PY" window-ids | LC_ALL=C sort -u || true
}

diff_new_line() {
  local before_list="$1"
  local after_list="$2"
  LC_ALL=C comm -13 <(printf '%s\n' "$before_list" | sed '/^$/d' | LC_ALL=C sort -u) <(printf '%s\n' "$after_list" | sed '/^$/d' | LC_ALL=C sort -u) | head -n 1 || true
}

run_target_macos() {
  local result_json="$1"
  local captures_jsonl="$RUN_META_DIR/captures_macos.jsonl"

  if [ "$(uname -s)" != "Darwin" ]; then
    write_target_result "$result_json" "macos" "skipped" "macOS target requires Darwin host" "none" "$captures_jsonl"
    return 0
  fi
  local desktop_bin=""
  if ! desktop_bin="$(find_cli agent-desktop)"; then
    write_target_result "$result_json" "macos" "skipped" "agent-desktop not found in PATH" "none" "$captures_jsonl"
    return 0
  fi
  if [ ! -d "$MACOS_APP" ]; then
    write_target_result "$result_json" "macos" "skipped" "macOS app bundle not found at $MACOS_APP (run make app-ui)" "none" "$captures_jsonl"
    return 0
  fi
  local app_abs
  app_abs="$(resolve_abs_path "$MACOS_APP")"
  local exec_prefix="${app_abs}/Contents/MacOS/"

  # Snapshot pre-existing PIDs and window IDs so we ONLY interact with & terminate our spawned instance.
  local before_pids before_wids
  before_pids="$(list_app_pids "$exec_prefix")"
  before_wids="$(list_sorted_window_ids "$desktop_bin")"

  local first_theme="${THEME_ARR[0]:-dark}"
  local first_route="${ROUTE_ARR[0]:-bot/assistant}"
  local first_route_url
  first_route_url="$(python3 "$SEED_PY" route-url --platform macos --base-url "$URL" --route "$first_route" --theme "$first_theme" --lang "$LANG_CODE")"

  local spawned_pid=""
  cleanup_macos() {
    if [ -n "$spawned_pid" ] && kill -0 "$spawned_pid" 2>/dev/null; then
      kill -TERM "$spawned_pid" 2>/dev/null || true
      local i=0
      while [ "$i" -lt 30 ] && kill -0 "$spawned_pid" 2>/dev/null; do
        sleep 0.1
        i=$((i + 1))
      done
      if kill -0 "$spawned_pid" 2>/dev/null; then
        kill -KILL "$spawned_pid" 2>/dev/null || true
      fi
    fi
  }
  trap cleanup_macos EXIT

  # Launch in background without stealing focus (-g -n -F) with isolated regression env vars.
  local -a open_args=(
    -g -n -F "$app_abs"
    --env "PEBBLE_REGRESSION_URL=$URL"
    --env "PEBBLE_REGRESSION_THEME=$first_theme"
    --env "PEBBLE_REGRESSION_LANG=$LANG_CODE"
    --env "PEBBLE_REGRESSION_ROUTE=$first_route_url"
  )
  if [ -n "$TOKEN" ]; then
    open_args+=(--env "PEBBLE_REGRESSION_TOKEN=$TOKEN")
  fi
  if ! open "${open_args[@]}" >/dev/null 2>&1; then
    write_target_result "$result_json" "macos" "skipped" "failed to launch $app_abs via open -g -n" "none" "$captures_jsonl"
    return 0
  fi

  # Identify the newly spawned PID and window ID.
  local win_id=""
  local wait_i=0
  while [ "$wait_i" -lt 40 ]; do
    if [ -z "$spawned_pid" ]; then
      local cur_pids
      cur_pids="$(list_app_pids "$exec_prefix")"
      spawned_pid="$(diff_new_line "$before_pids" "$cur_pids")"
    fi
    local cur_wids
    cur_wids="$(list_sorted_window_ids "$desktop_bin")"
    win_id="$(diff_new_line "$before_wids" "$cur_wids")"
    if [ -n "$win_id" ]; then
      break
    fi
    sleep 0.25
    wait_i=$((wait_i + 1))
  done

  if [ -z "$win_id" ]; then
    cleanup_macos
    trap - EXIT
    write_target_result "$result_json" "macos" "skipped" "timed out locating new Pebble macOS window via agent-desktop" "terminated spawned pid ${spawned_pid:-unknown}" "$captures_jsonl"
    return 0
  fi

  local any_ok=0
  local any_fail=0
  local theme route
  for theme in "${THEME_ARR[@]}"; do
    for route in "${ROUTE_ARR[@]}"; do
      local deeplink
      deeplink="$(python3 "$SEED_PY" route-url --platform macos --base-url "$URL" --route "$route" --theme "$theme" --lang "$LANG_CODE")"
      open -g -a "$app_abs" "$deeplink" >/dev/null 2>&1 || true
      sleep_ms "$SETTLE_MS"

      local slug
      slug="$(sanitize_slug "$route")"
      local png_path="$OUT_DIR/macos_${slug}_${theme}.png"
      "$desktop_bin" screenshot --window-id "$win_id" "$png_path" >/dev/null 2>&1 || true
      append_capture_record "$captures_jsonl" "$route" "$theme" "$LANG_CODE" "macOS window" "$png_path"
      if python3 "$SEED_PY" check-png "$png_path" >/dev/null 2>&1; then
        any_ok=1
      else
        any_fail=1
      fi
    done
  done

  cleanup_macos
  trap - EXIT
  local status="ok"
  local reason=""
  if [ "$any_ok" -eq 0 ]; then
    status="skipped"
    reason="macOS capture produced no valid PNG files"
  elif [ "$any_fail" -eq 1 ]; then
    status="partial"
    reason="Some macOS screenshots failed sanity check"
  fi
  write_target_result "$result_json" "macos" "$status" "$reason" "terminated macOS regression pid ${spawned_pid:-none}" "$captures_jsonl"
}

run_target_wails() {
  local result_json="$1"
  local captures_jsonl="$RUN_META_DIR/captures_wails.jsonl"

  if [ "$(uname -s)" != "Darwin" ]; then
    write_target_result "$result_json" "wails" "skipped" "Wails macOS window capture requires Darwin host" "none" "$captures_jsonl"
    return 0
  fi
  local desktop_bin=""
  if ! desktop_bin="$(find_cli agent-desktop)"; then
    write_target_result "$result_json" "wails" "skipped" "agent-desktop not found in PATH" "none" "$captures_jsonl"
    return 0
  fi
  if [ -z "$WAILS_APP" ] || [ ! -d "$WAILS_APP" ]; then
    write_target_result "$result_json" "wails" "skipped" "Wails app bundle not provided or missing (pass --wails-app <tmp>/Pebble-wails.app)" "none" "$captures_jsonl"
    return 0
  fi
  local app_abs
  app_abs="$(resolve_abs_path "$WAILS_APP")"
  local exec_prefix="${app_abs}/Contents/MacOS/"
  local wails_data_dir
  wails_data_dir="$(mktemp -d "${TMPDIR:-/tmp}/pebble-wails-regress-XXXXXX")"

  local before_pids before_wids
  before_pids="$(list_app_pids "$exec_prefix")"
  before_wids="$(list_sorted_window_ids "$desktop_bin")"

  local spawned_pid=""
  cleanup_wails() {
    if [ -n "$spawned_pid" ] && kill -0 "$spawned_pid" 2>/dev/null; then
      kill -TERM "$spawned_pid" 2>/dev/null || true
      local i=0
      while [ "$i" -lt 30 ] && kill -0 "$spawned_pid" 2>/dev/null; do
        sleep 0.1
        i=$((i + 1))
      done
      if kill -0 "$spawned_pid" 2>/dev/null; then
        kill -KILL "$spawned_pid" 2>/dev/null || true
      fi
    fi
    rm -rf "$wails_data_dir"
  }
  trap cleanup_wails EXIT

  if ! open -g -n -F "$app_abs" \
    --env "BOT_HUB_DATA_DIR=$wails_data_dir" \
    --env "PEBBLE_DATA_DIR=$wails_data_dir" >/dev/null 2>&1; then
    cleanup_wails
    trap - EXIT
    write_target_result "$result_json" "wails" "skipped" "failed to launch $app_abs via open -g -n" "removed temp data dir" "$captures_jsonl"
    return 0
  fi

  local win_id=""
  local wait_i=0
  while [ "$wait_i" -lt 40 ]; do
    if [ -z "$spawned_pid" ]; then
      local cur_pids
      cur_pids="$(list_app_pids "$exec_prefix")"
      spawned_pid="$(diff_new_line "$before_pids" "$cur_pids")"
    fi
    local cur_wids
    cur_wids="$(list_sorted_window_ids "$desktop_bin")"
    win_id="$(diff_new_line "$before_wids" "$cur_wids")"
    if [ -n "$win_id" ]; then
      break
    fi
    sleep 0.25
    wait_i=$((wait_i + 1))
  done

  if [ -z "$win_id" ]; then
    cleanup_wails
    trap - EXIT
    write_target_result "$result_json" "wails" "skipped" "timed out locating new Wails window via agent-desktop" "terminated pid ${spawned_pid:-unknown} and removed temp dir" "$captures_jsonl"
    return 0
  fi

  sleep_ms "$SETTLE_MS"
  local png_path="$OUT_DIR/wails_desktop_setup.png"
  "$desktop_bin" screenshot --window-id "$win_id" "$png_path" >/dev/null 2>&1 || true
  append_capture_record "$captures_jsonl" "desktop-setup" "system" "$LANG_CODE" "Wails window" "$png_path"

  local status="ok"
  local reason=""
  if ! python3 "$SEED_PY" check-png "$png_path" >/dev/null 2>&1; then
    status="skipped"
    reason="Wails screenshot failed sanity check"
  fi

  cleanup_wails
  trap - EXIT
  write_target_result "$result_json" "wails" "$status" "$reason" "terminated Wails pid ${spawned_pid:-none} and removed isolated data dir" "$captures_jsonl"
}

run_target_sim() {
  local target="$1"       # ios | ipad
  local sim_kind="$2"     # iphone | ipad
  local explicit_udid="$3"
  local result_json="$4"
  local captures_jsonl="$RUN_META_DIR/captures_${target}.jsonl"

  if ! command -v xcrun >/dev/null 2>&1; then
    write_target_result "$result_json" "$target" "skipped" "xcrun not available" "none" "$captures_jsonl"
    return 0
  fi

  local udid="$explicit_udid"
  if [ -z "$udid" ]; then
    udid="$(python3 "$SEED_PY" detect-sim --kind "$sim_kind" 2>/dev/null || true)"
  fi
  if [ -z "$udid" ]; then
    write_target_result "$result_json" "$target" "skipped" "no booted ${sim_kind} simulator detected (boot simulator or pass --${target}-udid)" "none" "$captures_jsonl"
    return 0
  fi

  local connect_url
  connect_url="$(python3 "$SEED_PY" connect-url --base-url "$URL" --token "$TOKEN")"
  if ! xcrun simctl openurl "$udid" "$connect_url" >/dev/null 2>&1; then
    write_target_result "$result_json" "$target" "skipped" "xcrun simctl openurl failed on simulator $udid (is Pebble installed?)" "none" "$captures_jsonl"
    return 0
  fi
  sleep_ms "$((SETTLE_MS + 600))"

  local any_ok=0
  local any_fail=0
  local theme route
  for theme in "${THEME_ARR[@]}"; do
    for route in "${ROUTE_ARR[@]}"; do
      local deeplink
      deeplink="$(python3 "$SEED_PY" route-url --platform "$target" --base-url "$URL" --route "$route" --theme "$theme" --lang "$LANG_CODE")"
      xcrun simctl openurl "$udid" "$deeplink" >/dev/null 2>&1 || true
      sleep_ms "$SETTLE_MS"

      local slug
      slug="$(sanitize_slug "$route")"
      local png_path="$OUT_DIR/${target}_${slug}_${theme}.png"
      xcrun simctl io "$udid" screenshot "$png_path" >/dev/null 2>&1 || true
      append_capture_record "$captures_jsonl" "$route" "$theme" "$LANG_CODE" "${sim_kind} simulator" "$png_path"
      if python3 "$SEED_PY" check-png "$png_path" >/dev/null 2>&1; then
        any_ok=1
      else
        any_fail=1
      fi
    done
  done

  local status="ok"
  local reason=""
  if [ "$any_ok" -eq 0 ]; then
    status="skipped"
    reason="${target} simulator capture produced no valid PNG files"
  elif [ "$any_fail" -eq 1 ]; then
    status="partial"
    reason="Some ${target} screenshots failed sanity check"
  fi
  write_target_result "$result_json" "$target" "$status" "$reason" "simulator $udid left clean (no daemon spawned)" "$captures_jsonl"
}

adb_start_view_intent() {
  local adb_bin="$1"
  local serial="$2"
  local intent_url="$3"
  local remote_cmd
  remote_cmd="$(python3 -c 'import shlex,sys; print(" ".join(shlex.quote(a) for a in ["am", "start", "-a", "android.intent.action.VIEW", "-d", sys.argv[1], "ai.pebble.android/.MainActivity"]))' "$intent_url")"
  "$adb_bin" -s "$serial" shell "$remote_cmd" >/dev/null 2>&1 || true
}

run_target_android() {
  local result_json="$1"
  local captures_jsonl="$RUN_META_DIR/captures_android.jsonl"
  local adb_bin=""
  if ! adb_bin="$(find_adb)"; then
    write_target_result "$result_json" "android" "skipped" "adb not found in PATH or ANDROID_HOME" "none" "$captures_jsonl"
    return 0
  fi

  local serial="$ANDROID_SERIAL"
  if [ -z "$serial" ]; then
    serial="$("$adb_bin" devices 2>/dev/null | tr -d '\r' | awk 'NR>1 && $2=="device" {print $1; exit}' || true)"
  fi
  if [ -z "$serial" ]; then
    write_target_result "$result_json" "android" "skipped" "no online Android device/emulator detected via adb devices" "none" "$captures_jsonl"
    return 0
  fi

  if ! "$adb_bin" -s "$serial" shell pm list packages ai.pebble.android 2>/dev/null | tr -d '\r' | grep -qx "package:ai.pebble.android"; then
    write_target_result "$result_json" "android" "skipped" "package ai.pebble.android not installed on $serial (build with make android-fast)" "none" "$captures_jsonl"
    return 0
  fi

  # Forward loopback sandbox port to device via adb reverse and always restore on exit.
  local reverse_port=""
  reverse_port="$(python3 -c 'import urllib.parse,sys; u=urllib.parse.urlparse(sys.argv[1]); print(u.port if (u.hostname in ("127.0.0.1","localhost","::1") and u.port) else "")' "$URL")"
  local reverse_added=0
  cleanup_android() {
    if [ "$reverse_added" -eq 1 ] && [ -n "$reverse_port" ]; then
      "$adb_bin" -s "$serial" reverse --remove "tcp:${reverse_port}" >/dev/null 2>&1 || true
    fi
  }
  trap cleanup_android EXIT

  if [ -n "$reverse_port" ]; then
    if "$adb_bin" -s "$serial" reverse "tcp:${reverse_port}" "tcp:${reverse_port}" >/dev/null 2>&1; then
      reverse_added=1
    fi
  fi

  local connect_url
  connect_url="$(python3 "$SEED_PY" connect-url --base-url "$URL" --token "$TOKEN")"
  adb_start_view_intent "$adb_bin" "$serial" "$connect_url"
  sleep_ms "$((SETTLE_MS + 600))"

  local any_ok=0
  local any_fail=0
  local theme route
  for theme in "${THEME_ARR[@]}"; do
    for route in "${ROUTE_ARR[@]}"; do
      local deeplink
      deeplink="$(python3 "$SEED_PY" route-url --platform android --base-url "$URL" --route "$route" --theme "$theme" --lang "$LANG_CODE")"
      adb_start_view_intent "$adb_bin" "$serial" "$deeplink"
      sleep_ms "$SETTLE_MS"

      local slug
      slug="$(sanitize_slug "$route")"
      local png_path="$OUT_DIR/android_${slug}_${theme}.png"
      "$adb_bin" -s "$serial" exec-out screencap -p > "$png_path" 2>/dev/null || true
      append_capture_record "$captures_jsonl" "$route" "$theme" "$LANG_CODE" "Android ($serial)" "$png_path"
      if python3 "$SEED_PY" check-png "$png_path" >/dev/null 2>&1; then
        any_ok=1
      else
        any_fail=1
      fi
    done
  done

  cleanup_android
  trap - EXIT
  local status="ok"
  local reason=""
  if [ "$any_ok" -eq 0 ]; then
    status="skipped"
    reason="Android capture produced no valid PNG files"
  elif [ "$any_fail" -eq 1 ]; then
    status="partial"
    reason="Some Android screenshots failed sanity check"
  fi
  local cleanup_msg="device $serial"
  if [ "$reverse_added" -eq 1 ]; then
    cleanup_msg="removed adb reverse tcp:${reverse_port} on $serial"
  fi
  write_target_result "$result_json" "android" "$status" "$reason" "$cleanup_msg" "$captures_jsonl"
}

# --- Argument Parsing & Orchestration ---

URL=""
TOKEN=""
OUT_DIR=""
TARGETS_CSV="web,macos,ios,ipad,android"
ROUTES_CSV="bot/assistant,settings/general"
THEMES_CSV="dark,light"
LANG_CODE="zh-CN"
GALLERY_PATH=""
MACOS_APP="$REPO_ROOT/bin/Pebble.app"
WAILS_APP=""
IOS_UDID=""
IPAD_UDID=""
ANDROID_SERIAL=""
AUTO_SANDBOX=0
SANDBOX_PRESET="full"
SANDBOX_BIN=""
SANDBOX_WEB_DIR=""
SETTLE_MS=900

while [ "$#" -gt 0 ]; do
  case "$1" in
    --url=*) URL="${1#*=}" ;;
    --url) shift; URL="${1:-}" ;;
    --token=*) TOKEN="${1#*=}" ;;
    --token) shift; TOKEN="${1:-}" ;;
    --out=*) OUT_DIR="${1#*=}" ;;
    --out) shift; OUT_DIR="${1:-}" ;;
    --targets=*) TARGETS_CSV="${1#*=}" ;;
    --targets) shift; TARGETS_CSV="${1:-}" ;;
    --routes=*) ROUTES_CSV="${1#*=}" ;;
    --routes) shift; ROUTES_CSV="${1:-}" ;;
    --themes=*) THEMES_CSV="${1#*=}" ;;
    --themes) shift; THEMES_CSV="${1:-}" ;;
    --lang=*) LANG_CODE="${1#*=}" ;;
    --lang) shift; LANG_CODE="${1:-}" ;;
    --gallery=*) GALLERY_PATH="${1#*=}" ;;
    --gallery) shift; GALLERY_PATH="${1:-}" ;;
    --macos-app=*) MACOS_APP="${1#*=}" ;;
    --macos-app) shift; MACOS_APP="${1:-}" ;;
    --wails-app=*) WAILS_APP="${1#*=}" ;;
    --wails-app) shift; WAILS_APP="${1:-}" ;;
    --ios-udid=*) IOS_UDID="${1#*=}" ;;
    --ios-udid) shift; IOS_UDID="${1:-}" ;;
    --ipad-udid=*) IPAD_UDID="${1#*=}" ;;
    --ipad-udid) shift; IPAD_UDID="${1:-}" ;;
    --android-serial=*) ANDROID_SERIAL="${1#*=}" ;;
    --android-serial) shift; ANDROID_SERIAL="${1:-}" ;;
    --auto-sandbox) AUTO_SANDBOX=1 ;;
    --preset=*) SANDBOX_PRESET="${1#*=}" ;;
    --preset) shift; SANDBOX_PRESET="${1:-}" ;;
    --bin=*) SANDBOX_BIN="${1#*=}" ;;
    --bin) shift; SANDBOX_BIN="${1:-}" ;;
    --web-dir=*) SANDBOX_WEB_DIR="${1#*=}" ;;
    --web-dir) shift; SANDBOX_WEB_DIR="${1:-}" ;;
    --settle-ms=*) SETTLE_MS="${1#*=}" ;;
    --settle-ms) shift; SETTLE_MS="${1:-}" ;;
    -h|--help) usage; exit 0 ;;
    *) echo "ERROR: unknown option: $1" >&2; usage; exit 2 ;;
  esac
  shift
done

if [ -z "$OUT_DIR" ]; then
  echo "ERROR: --out <dir> is required" >&2
  usage
  exit 2
fi
if [ "$AUTO_SANDBOX" -eq 0 ] && [ -z "$URL" ]; then
  echo "ERROR: either --url <url> or --auto-sandbox is required" >&2
  usage
  exit 2
fi

mkdir -p "$OUT_DIR"
OUT_DIR="$(resolve_abs_path "$OUT_DIR")"
if [ -z "$GALLERY_PATH" ]; then
  GALLERY_PATH="$OUT_DIR/ui_regression_gallery.md"
else
  GALLERY_PATH="$(resolve_abs_path "$GALLERY_PATH")"
fi

RUN_META_DIR="$(mktemp -d "${TMPDIR:-/tmp}/pebble-ui-regress-meta-XXXXXX")"
AUTO_SANDBOX_DIR=""
SANDBOX_STOPPED=0

cleanup_orchestrator() {
  if [ -n "$AUTO_SANDBOX_DIR" ] && [ "$SANDBOX_STOPPED" -eq 0 ]; then
    "$SANDBOX_SH" stop "$AUTO_SANDBOX_DIR" >/dev/null 2>&1 || true
    SANDBOX_STOPPED=1
  fi
  rm -rf "$RUN_META_DIR"
}
trap cleanup_orchestrator EXIT

if [ "$AUTO_SANDBOX" -eq 1 ]; then
  sb_args=(start --preset="$SANDBOX_PRESET" --json)
  if [ -n "$SANDBOX_BIN" ]; then
    sb_args+=(--bin="$SANDBOX_BIN")
  fi
  if [ -n "$SANDBOX_WEB_DIR" ]; then
    sb_args+=(--web-dir="$SANDBOX_WEB_DIR")
  fi
  if [ -n "$TOKEN" ]; then
    sb_args+=(--token="$TOKEN")
  fi
  sb_json="$("$SANDBOX_SH" "${sb_args[@]}")"
  {
    IFS= read -r URL || true
    IFS= read -r TOKEN || true
    IFS= read -r AUTO_SANDBOX_DIR || true
  } < <(python3 -c 'import json,sys; d=json.loads(sys.argv[1]); print(d["url"]); print(d.get("token","")); print(d["dir"])' "$sb_json")
fi

# Guard against accidentally targeting the live default port 3789.
URL_PORT="$(python3 -c 'import urllib.parse,sys; u=urllib.parse.urlparse(sys.argv[1]); print(u.port or "")' "$URL")"
if [ "$URL_PORT" = "3789" ]; then
  echo "ERROR: refusing to run UI regression against default production port 3789 ($URL)" >&2
  exit 1
fi

IFS=',' read -r -a TARGET_ARR <<< "$TARGETS_CSV"
IFS=',' read -r -a _RAW_ROUTES <<< "$ROUTES_CSV"
IFS=',' read -r -a _RAW_THEMES <<< "$THEMES_CSV"

ROUTE_ARR=()
for _r in ${_RAW_ROUTES[@]+"${_RAW_ROUTES[@]}"}; do
  _r="$(printf '%s' "$_r" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')"
  [ -n "$_r" ] && ROUTE_ARR+=("$_r")
done

THEME_ARR=()
for _t in ${_RAW_THEMES[@]+"${_RAW_THEMES[@]}"}; do
  _t="$(printf '%s' "$_t" | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')"
  [ -n "$_t" ] && THEME_ARR+=("$_t")
done

PIDS=()
RESULT_FILES=()
for raw_target in "${TARGET_ARR[@]}"; do
  target="$(printf '%s' "$raw_target" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')"
  [ -z "$target" ] && continue
  res_file="$RUN_META_DIR/result_${target}.json"
  RESULT_FILES+=("$res_file")
  case "$target" in
    web)
      run_target_web "$res_file" &
      PIDS+=("$!")
      ;;
    macos)
      run_target_macos "$res_file" &
      PIDS+=("$!")
      ;;
    ios)
      run_target_sim "ios" "iphone" "$IOS_UDID" "$res_file" &
      PIDS+=("$!")
      ;;
    ipad)
      run_target_sim "ipad" "ipad" "$IPAD_UDID" "$res_file" &
      PIDS+=("$!")
      ;;
    android)
      run_target_android "$res_file" &
      PIDS+=("$!")
      ;;
    wails)
      run_target_wails "$res_file" &
      PIDS+=("$!")
      ;;
    *)
      write_target_result "$res_file" "$target" "skipped" "unknown target '$target'" "none" "$RUN_META_DIR/empty_${target}.jsonl"
      ;;
  esac
done

if [ "${#PIDS[@]}" -gt 0 ]; then
  for pid in "${PIDS[@]}"; do
    wait "$pid" || true
  done
fi

CLEANUP_SUMMARY="隔离实例保持由调用方管理"
if [ -n "$AUTO_SANDBOX_DIR" ]; then
  "$SANDBOX_SH" stop "$AUTO_SANDBOX_DIR" >/dev/null 2>&1 || true
  SANDBOX_STOPPED=1
  CLEANUP_SUMMARY="已自动终止隔离测试服务（端口 ${URL_PORT} 已释放）并清理临时目录"
fi

COMBINED_META="$RUN_META_DIR/run_meta.json"
python3 - "$COMBINED_META" "$URL" "$ROUTES_CSV" "$THEMES_CSV" "$LANG_CODE" "$CLEANUP_SUMMARY" ${RESULT_FILES[@]+"${RESULT_FILES[@]}"} <<'PY'
import json, sys
from datetime import datetime, timezone
from pathlib import Path

out_file, url, routes_csv, themes_csv, lang, base_cleanup, *res_files = sys.argv[1:]
targets = []
cleanup_parts = [base_cleanup]
for rf in res_files:
    p = Path(rf)
    if not p.exists():
        continue
    d = json.loads(p.read_text(encoding="utf-8"))
    targets.append(d)
    c = str(d.get("cleanup", "")).strip()
    if c and c != "none":
        cleanup_parts.append(f"{d.get('target')}: {c}")

payload = {
    "url": url,
    "routes": [r.strip() for r in routes_csv.split(",") if r.strip()],
    "themes": [t.strip() for t in themes_csv.split(",") if t.strip()],
    "lang": lang,
    "generatedAt": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "cleanupStatus": "；".join(cleanup_parts),
    "targets": targets,
}
Path(out_file).write_text(json.dumps(payload, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
PY

python3 "$SEED_PY" generate-gallery --meta "$COMBINED_META" --out "$GALLERY_PATH" >/dev/null
echo "Gallery generated: $GALLERY_PATH"
