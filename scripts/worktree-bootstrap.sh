#!/usr/bin/env bash
set -euo pipefail

WEB_ONLY=0
WARM_XCODE=0

usage() {
  cat <<'EOF'
Usage: scripts/worktree-bootstrap.sh [--web-only] [--warm-xcode]

Bootstrap a git worktree from the main worktree without mutating it:
  - APFS-clone web/node_modules when package-lock.json matches
  - Copy apps/apple/Config/Signing.local.xcconfig when present
  - With --warm-xcode, APFS-clone build/apple-mac and build/apple-ios-sim
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --web-only)
      WEB_ONLY=1
      shift
      ;;
    --warm-xcode)
      WARM_XCODE=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "worktree-bootstrap: unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

ROOT="$(cd "$(dirname "$0")/.." && pwd -P)"

MAIN_RAW="$(git -C "$ROOT" worktree list --porcelain 2>/dev/null | awk '/^worktree / { sub(/^worktree /, ""); print; exit }')"
if [ -z "$MAIN_RAW" ] || [ ! -d "$MAIN_RAW" ]; then
  echo "worktree-bootstrap: unable to detect main worktree; skipping."
  exit 0
fi

MAIN_ROOT="$(cd "$MAIN_RAW" && pwd -P)"
if [ "$ROOT" = "$MAIN_ROOT" ]; then
  echo "worktree-bootstrap: already in main worktree; nothing to do."
  exit 0
fi

ACTIVE_TMP=""
cleanup() {
  if [ -n "$ACTIVE_TMP" ] && [ -e "$ACTIVE_TMP" ]; then
    rm -rf "$ACTIVE_TMP"
  fi
}
trap cleanup EXIT

CLONE_METHOD=""
clone_tree() {
  local src="$1" dst="$2"
  local parent tmp
  parent="$(dirname "$dst")"
  mkdir -p "$parent"
  tmp="$parent/.bootstrap-tmp.$$.$RANDOM"
  ACTIVE_TMP="$tmp"
  rm -rf "$tmp"
  if cp -cR "$src" "$tmp" 2>/dev/null; then
    mv "$tmp" "$dst"
    ACTIVE_TMP=""
    CLONE_METHOD="APFS clone"
    return 0
  fi
  rm -rf "$tmp"
  cp -R "$src" "$tmp"
  mv "$tmp" "$dst"
  ACTIVE_TMP=""
  CLONE_METHOD="copy"
}

# 1. Isolated web/node_modules copy (never a shared symlink)
if [ -d "$ROOT/web/node_modules" ] || [ -L "$ROOT/web/node_modules" ]; then
  echo "worktree-bootstrap: web/node_modules already present, skipped."
elif [ ! -d "$MAIN_ROOT/web/node_modules" ]; then
  echo "worktree-bootstrap: main worktree has no web/node_modules, skipped."
elif [ ! -f "$ROOT/web/package-lock.json" ] || [ ! -f "$MAIN_ROOT/web/package-lock.json" ] \
  || ! cmp -s "$ROOT/web/package-lock.json" "$MAIN_ROOT/web/package-lock.json"; then
  echo "worktree-bootstrap: web/package-lock.json differs from main worktree, skipped (run 'cd web && npm ci')."
else
  clone_tree "$MAIN_ROOT/web/node_modules" "$ROOT/web/node_modules"
  rm -rf "$ROOT/web/node_modules/.tmp"
  echo "worktree-bootstrap: web/node_modules cloned from main worktree ($CLONE_METHOD)."
fi

if [ "$WEB_ONLY" = "1" ]; then
  exit 0
fi

# 2. Local Apple signing xcconfig
SIGNING_REL="apps/apple/Config/Signing.local.xcconfig"
if [ -f "$ROOT/$SIGNING_REL" ] || [ -L "$ROOT/$SIGNING_REL" ]; then
  echo "worktree-bootstrap: $SIGNING_REL already present, skipped."
elif [ -f "$MAIN_ROOT/$SIGNING_REL" ]; then
  mkdir -p "$(dirname "$ROOT/$SIGNING_REL")"
  cp "$MAIN_ROOT/$SIGNING_REL" "$ROOT/$SIGNING_REL"
  echo "worktree-bootstrap: $SIGNING_REL copied from main worktree."
else
  echo "worktree-bootstrap: $SIGNING_REL not found in main worktree, skipped."
fi

# 3. Optional Xcode derived data warm-up
if [ "$WARM_XCODE" = "1" ]; then
  for rel in build/apple-mac build/apple-ios-sim; do
    if [ -d "$ROOT/$rel" ] || [ -L "$ROOT/$rel" ]; then
      echo "worktree-bootstrap: $rel already present, skipped."
    elif [ -d "$MAIN_ROOT/$rel" ]; then
      clone_tree "$MAIN_ROOT/$rel" "$ROOT/$rel"
      echo "worktree-bootstrap: $rel cloned from main worktree ($CLONE_METHOD)."
    else
      echo "worktree-bootstrap: $rel not found in main worktree, skipped."
    fi
  done
fi
