#!/usr/bin/env python3
"""Isolated regression sandbox seeder, route builder, and gallery generator.

Uses Python 3 standard library only (zero third-party dependencies).
Schema matches internal/state/db.go, internal/config/config.go, and internal/memory/.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import secrets
import socket
import sqlite3
import subprocess
import sys
import time
import urllib.parse
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any

FORBIDDEN_DEFAULT_PORT = 3789
PNG_MAGIC = b"\x89PNG\r\n\x1a\n"
MIN_PNG_BYTES = 1024
VALID_PRESETS = ("chat", "settings", "stage", "full")

# Exact SQLite schema matching internal/state/db.go + ensureMessagesSyncColumns.
SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
  id                         TEXT PRIMARY KEY,
  bot_id                     TEXT NOT NULL,
  runtime_session_id         TEXT NOT NULL DEFAULT '',
  harness                    TEXT NOT NULL DEFAULT '',
  provider                   TEXT NOT NULL DEFAULT '',
  model                      TEXT NOT NULL DEFAULT '',
  status                     TEXT NOT NULL DEFAULT 'active',
  title                      TEXT NOT NULL DEFAULT '',
  last_error                 TEXT NOT NULL DEFAULT '',
  handoff_note               TEXT NOT NULL DEFAULT '',
  turn_count                 INTEGER NOT NULL DEFAULT 0,
  total_cost_usd             REAL NOT NULL DEFAULT 0,
  last_input_tokens          INTEGER NOT NULL DEFAULT 0,
  last_cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
  last_cache_write_tokens    INTEGER NOT NULL DEFAULT 0,
  last_context_tokens        INTEGER NOT NULL DEFAULT 0,
  last_context_window_tokens INTEGER NOT NULL DEFAULT 0,
  last_cache_touch_at        TEXT NOT NULL DEFAULT '',
  created_at                 TEXT NOT NULL,
  last_active_at             TEXT NOT NULL,
  ended_at                   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sessions_bot_active ON sessions(bot_id, last_active_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_runtime    ON sessions(runtime_session_id);

CREATE TABLE IF NOT EXISTS messages (
  id                 INTEGER PRIMARY KEY AUTOINCREMENT,
  msg_uid            TEXT NOT NULL UNIQUE,
  session_id         TEXT NOT NULL DEFAULT '',
  bot_id             TEXT NOT NULL,
  turn               INTEGER NOT NULL DEFAULT 0,
  role               TEXT NOT NULL,
  sender             TEXT NOT NULL DEFAULT '',
  recipient          TEXT NOT NULL DEFAULT '',
  text               TEXT NOT NULL,
  media_json         TEXT NOT NULL DEFAULT '[]',
  stage_json         TEXT NOT NULL DEFAULT '',
  tools_json         TEXT NOT NULL DEFAULT '[]',
  duration_ms        INTEGER NOT NULL DEFAULT 0,
  cost_usd           REAL NOT NULL DEFAULT 0,
  input_tokens       INTEGER NOT NULL DEFAULT 0,
  output_tokens      INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  context_tokens     INTEGER NOT NULL DEFAULT 0,
  cache_hit_rate     REAL NOT NULL DEFAULT -1,
  rotation_json      TEXT NOT NULL DEFAULT '',
  created_at         TEXT NOT NULL,
  client_msg_id      TEXT NOT NULL DEFAULT '',
  origin_host        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_messages_session_turn ON messages(session_id, turn, id);
CREATE INDEX IF NOT EXISTS idx_messages_bot_id       ON messages(bot_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_messages_client_msg   ON messages(bot_id, client_msg_id) WHERE client_msg_id != '';

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  text,
  content='messages',
  content_rowid='id',
  tokenize='trigram'
);

CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, text) VALUES (new.id, new.text);
END;

CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, text) VALUES ('delete', old.id, old.text);
END;

CREATE TRIGGER IF NOT EXISTS messages_au AFTER UPDATE OF text ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, text) VALUES ('delete', old.id, old.text);
  INSERT INTO messages_fts(rowid, text) VALUES (new.id, new.text);
END;

CREATE TABLE IF NOT EXISTS routine_runs (
  id            TEXT PRIMARY KEY,
  bot_id        TEXT NOT NULL,
  routine_id    TEXT NOT NULL,
  routine_name  TEXT NOT NULL DEFAULT '',
  trigger       TEXT NOT NULL DEFAULT 'schedule',
  status        TEXT NOT NULL DEFAULT 'ok',
  delivery      TEXT NOT NULL DEFAULT 'receipt',
  model         TEXT NOT NULL DEFAULT '',
  output        TEXT NOT NULL DEFAULT '',
  error         TEXT NOT NULL DEFAULT '',
  duration_ms   INTEGER NOT NULL DEFAULT 0,
  cost_usd      REAL NOT NULL DEFAULT 0,
  input_tokens  INTEGER NOT NULL DEFAULT 0,
  output_tokens INTEGER NOT NULL DEFAULT 0,
  started_at    TEXT NOT NULL,
  finished_at   TEXT NOT NULL,
  injected_at   TEXT NOT NULL DEFAULT '',
  slot_key      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_routine_runs_bot_routine ON routine_runs(bot_id, routine_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_routine_runs_pending     ON routine_runs(bot_id, delivery, status, injected_at);
CREATE INDEX IF NOT EXISTS idx_routine_runs_slot_key    ON routine_runs(slot_key);

CREATE TABLE IF NOT EXISTS push_devices (
  device_id                 TEXT PRIMARY KEY,
  platform                  TEXT NOT NULL,
  env                       TEXT NOT NULL DEFAULT 'production',
  bundle_id                 TEXT NOT NULL DEFAULT '',
  push_token                TEXT NOT NULL DEFAULT '',
  live_activity_start_token TEXT NOT NULL DEFAULT '',
  activity_tokens_json      TEXT NOT NULL DEFAULT '{}',
  enabled                   INTEGER NOT NULL DEFAULT 1,
  updated_at                TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sync_files (
  path       TEXT PRIMARY KEY,
  sha256     TEXT NOT NULL DEFAULT '',
  size       INTEGER NOT NULL DEFAULT 0,
  mtime_unix INTEGER NOT NULL DEFAULT 0,
  deleted    INTEGER NOT NULL DEFAULT 0,
  vc_json    TEXT NOT NULL DEFAULT '{}',
  updated_by TEXT NOT NULL DEFAULT '',
  updated_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS memory_docs (
  doc_id         TEXT PRIMARY KEY,
  path           TEXT NOT NULL UNIQUE,
  scope          TEXT NOT NULL DEFAULT 'global',
  bot_id         TEXT NOT NULL DEFAULT '',
  doc_type       TEXT NOT NULL DEFAULT 'item',
  kind           TEXT NOT NULL DEFAULT '',
  title          TEXT NOT NULL DEFAULT '',
  body           TEXT NOT NULL DEFAULT '',
  why            TEXT NOT NULL DEFAULT '',
  tags_json      TEXT NOT NULL DEFAULT '[]',
  status         TEXT NOT NULL DEFAULT 'active',
  pin            INTEGER NOT NULL DEFAULT 0,
  confidence     REAL NOT NULL DEFAULT 0.8,
  valid_from     TEXT NOT NULL DEFAULT '',
  valid_until    TEXT NOT NULL DEFAULT '',
  superseded_by  TEXT NOT NULL DEFAULT '',
  source_session TEXT NOT NULL DEFAULT '',
  source_author  TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL DEFAULT '',
  updated_at     TEXT NOT NULL DEFAULT '',
  mtime_unix     INTEGER NOT NULL DEFAULT 0,
  size           INTEGER NOT NULL DEFAULT 0,
  sha256         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_memory_docs_scope_bot ON memory_docs(scope, bot_id, status);
CREATE INDEX IF NOT EXISTS idx_memory_docs_type      ON memory_docs(doc_type, updated_at DESC);

CREATE TABLE IF NOT EXISTS memory_chunks (
  chunk_id    TEXT PRIMARY KEY,
  doc_id      TEXT NOT NULL,
  chunk_index INTEGER NOT NULL DEFAULT 0,
  heading     TEXT NOT NULL DEFAULT '',
  start_line  INTEGER NOT NULL DEFAULT 1,
  end_line    INTEGER NOT NULL DEFAULT 1,
  text        TEXT NOT NULL,
  sha256      TEXT NOT NULL DEFAULT '',
  FOREIGN KEY(doc_id) REFERENCES memory_docs(doc_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_memory_chunks_doc ON memory_chunks(doc_id, chunk_index);

CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts_uni USING fts5(
  chunk_id UNINDEXED,
  doc_id UNINDEXED,
  title,
  tags,
  text,
  tokenize='unicode61 remove_diacritics 2'
);

CREATE VIRTUAL TABLE IF NOT EXISTS memory_fts_tri USING fts5(
  chunk_id UNINDEXED,
  doc_id UNINDEXED,
  title,
  tags,
  text,
  tokenize='trigram'
);

CREATE TABLE IF NOT EXISTS memory_embeddings (
  chunk_id   TEXT PRIMARY KEY,
  model      TEXT NOT NULL DEFAULT '',
  dim        INTEGER NOT NULL DEFAULT 0,
  vec        BLOB NOT NULL,
  updated_at TEXT NOT NULL DEFAULT '',
  FOREIGN KEY(chunk_id) REFERENCES memory_chunks(chunk_id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS memory_stats (
  doc_id           TEXT PRIMARY KEY,
  access_count     INTEGER NOT NULL DEFAULT 0,
  last_accessed_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS memory_dismissed (
  fingerprint  TEXT PRIMARY KEY,
  scope        TEXT NOT NULL DEFAULT '',
  bot_id       TEXT NOT NULL DEFAULT '',
  summary      TEXT NOT NULL DEFAULT '',
  dismissed_at TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS bot_tasks (
  id                 TEXT PRIMARY KEY,
  bot_id             TEXT NOT NULL,
  kind               TEXT NOT NULL DEFAULT 'worker',
  title              TEXT NOT NULL DEFAULT '',
  prompt             TEXT NOT NULL DEFAULT '',
  status             TEXT NOT NULL DEFAULT 'queued',
  device_id          TEXT NOT NULL DEFAULT 'local',
  harness            TEXT NOT NULL DEFAULT '',
  model              TEXT NOT NULL DEFAULT '',
  permission_mode    TEXT NOT NULL DEFAULT '',
  workdir            TEXT NOT NULL DEFAULT '',
  workspace_id       TEXT NOT NULL DEFAULT '',
  isolation          TEXT NOT NULL DEFAULT '',
  worktree_branch    TEXT NOT NULL DEFAULT '',
  worktree_path      TEXT NOT NULL DEFAULT '',
  checkpoint_ref     TEXT NOT NULL DEFAULT '',
  delivery           TEXT NOT NULL DEFAULT 'receipt',
  depends_on_json    TEXT NOT NULL DEFAULT '[]',
  parent_task_id     TEXT NOT NULL DEFAULT '',
  routine_id         TEXT NOT NULL DEFAULT '',
  routine_name       TEXT NOT NULL DEFAULT '',
  trigger            TEXT NOT NULL DEFAULT '',
  slot_key           TEXT NOT NULL DEFAULT '',
  runtime_session_id TEXT NOT NULL DEFAULT '',
  output             TEXT NOT NULL DEFAULT '',
  error              TEXT NOT NULL DEFAULT '',
  tools_json         TEXT NOT NULL DEFAULT '[]',
  duration_ms        INTEGER NOT NULL DEFAULT 0,
  cost_usd           REAL NOT NULL DEFAULT 0,
  input_tokens       INTEGER NOT NULL DEFAULT 0,
  output_tokens      INTEGER NOT NULL DEFAULT 0,
  created_at         TEXT NOT NULL,
  started_at         TEXT NOT NULL DEFAULT '',
  finished_at        TEXT NOT NULL DEFAULT '',
  injected_at        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_bot_tasks_bot_created ON bot_tasks(bot_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_bot_tasks_status      ON bot_tasks(status);
CREATE INDEX IF NOT EXISTS idx_bot_tasks_routine     ON bot_tasks(bot_id, routine_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_bot_tasks_slot_key    ON bot_tasks(slot_key);
CREATE INDEX IF NOT EXISTS idx_bot_tasks_pending     ON bot_tasks(bot_id, delivery, status, injected_at);

CREATE TABLE IF NOT EXISTS bot_task_events (
  seq          INTEGER PRIMARY KEY AUTOINCREMENT,
  task_id      TEXT NOT NULL,
  bot_id       TEXT NOT NULL,
  event_type   TEXT NOT NULL,
  payload_json TEXT NOT NULL DEFAULT '{}',
  created_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_bot_task_events_task_seq ON bot_task_events(task_id, seq);

CREATE TABLE IF NOT EXISTS bot_stage_latest (
  bot_id     TEXT PRIMARY KEY,
  stage_json TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sync_conflicts (
  conflict_id   TEXT PRIMARY KEY,
  path          TEXT NOT NULL,
  local_host    TEXT NOT NULL DEFAULT '',
  remote_host   TEXT NOT NULL DEFAULT '',
  winner_sha    TEXT NOT NULL DEFAULT '',
  conflict_sha  TEXT NOT NULL DEFAULT '',
  conflict_path TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL DEFAULT 'unresolved',
  resolution    TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL,
  resolved_at   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_sync_conflicts_status ON sync_conflicts(status, created_at DESC);

CREATE TABLE IF NOT EXISTS cache_window_profiles (
  profile_key       TEXT PRIMARY KEY,
  harness           TEXT NOT NULL,
  provider          TEXT NOT NULL DEFAULT '',
  model             TEXT NOT NULL DEFAULT '',
  status            TEXT NOT NULL DEFAULT 'unknown',
  lower_bound_sec   INTEGER NOT NULL DEFAULT 0,
  upper_bound_sec   INTEGER NOT NULL DEFAULT 0,
  estimated_ttl_sec INTEGER NOT NULL DEFAULT 0,
  confidence        REAL NOT NULL DEFAULT 0,
  sample_count      INTEGER NOT NULL DEFAULT 0,
  last_probed_at    TEXT NOT NULL DEFAULT '',
  last_observed_at  TEXT NOT NULL DEFAULT '',
  updated_at        TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS cache_window_observations (
  id                 INTEGER PRIMARY KEY AUTOINCREMENT,
  profile_key        TEXT NOT NULL,
  bot_id             TEXT NOT NULL DEFAULT '',
  harness            TEXT NOT NULL,
  provider           TEXT NOT NULL DEFAULT '',
  model              TEXT NOT NULL DEFAULT '',
  source             TEXT NOT NULL,
  idle_sec           INTEGER NOT NULL,
  hit                INTEGER NOT NULL,
  context_tokens     INTEGER NOT NULL DEFAULT 0,
  cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
  cache_write_tokens INTEGER NOT NULL DEFAULT 0,
  created_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_cache_window_obs_profile_created
  ON cache_window_observations(profile_key, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_cache_window_obs_bot_created
  ON cache_window_observations(bot_id, created_at DESC);

CREATE TABLE IF NOT EXISTS context_rotations (
  id                               TEXT PRIMARY KEY,
  bot_id                           TEXT NOT NULL,
  old_session_id                   TEXT NOT NULL DEFAULT '',
  new_session_id                   TEXT NOT NULL DEFAULT '',
  harness                          TEXT NOT NULL DEFAULT '',
  provider                         TEXT NOT NULL DEFAULT '',
  model                            TEXT NOT NULL DEFAULT '',
  reason                           TEXT NOT NULL DEFAULT '',
  idle_sec                         INTEGER NOT NULL DEFAULT 0,
  effective_ttl_sec                INTEGER NOT NULL DEFAULT 0,
  hit_prob                         REAL NOT NULL DEFAULT 0,
  prev_context_tokens              INTEGER NOT NULL DEFAULT 0,
  seed_messages                    INTEGER NOT NULL DEFAULT 0,
  seed_chars                       INTEGER NOT NULL DEFAULT 0,
  memory_snapshot_chars            INTEGER NOT NULL DEFAULT 0,
  est_seed_tokens                  INTEGER NOT NULL DEFAULT 0,
  actual_first_turn_context_tokens INTEGER NOT NULL DEFAULT 0,
  saved_tokens                     INTEGER NOT NULL DEFAULT 0,
  divider_msg_uid                  TEXT NOT NULL DEFAULT '',
  created_at                       TEXT NOT NULL,
  completed_at                     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_context_rotations_bot_created
  ON context_rotations(bot_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_context_rotations_new_session
  ON context_rotations(new_session_id);
"""


def iso_utc(dt: datetime) -> str:
    return dt.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def pick_free_port(host: str = "127.0.0.1") -> int:
    """Bind an ephemeral loopback port and guarantee it is never 3789."""
    if host not in ("127.0.0.1", "localhost", "::1"):
        raise ValueError(f"regression sandbox must bind loopback only, got host={host!r}")
    for _ in range(32):
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            s.bind((host, 0))
            port = int(s.getsockname()[1])
            if port != FORBIDDEN_DEFAULT_PORT and port > 1024:
                return port
    raise RuntimeError("unable to allocate a free loopback port")


def wait_port_free(port: int, host: str = "127.0.0.1", timeout: float = 5.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
            s.settimeout(0.2)
            if s.connect_ex((host, port)) != 0:
                return True
        time.sleep(0.1)
    return False


def is_loopback_url(raw_url: str) -> bool:
    parsed = urllib.parse.urlparse(raw_url.strip())
    if parsed.scheme not in ("http", "https"):
        return False
    host = (parsed.hostname or "").lower()
    return host in ("127.0.0.1", "localhost", "::1")


def validate_sandbox_dir(target_dir: Path) -> Path:
    resolved = target_dir.resolve()
    if (resolved / "go.mod").exists() or (resolved / ".git").exists():
        raise ValueError(
            f"refusing to seed into a git/Go repository directory: {resolved}"
        )
    if resolved == Path("/") or resolved == Path.home():
        raise ValueError(f"refusing to use unsafe sandbox directory: {resolved}")
    return resolved


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _write_text_file(path: Path, text: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")


def _build_config(port: int, token: str) -> dict[str, Any]:
    http_cfg: dict[str, Any] = {
        "enabled": True,
        "host": "127.0.0.1",
        "port": port,
    }
    if token:
        http_cfg["apiToken"] = token

    return {
        "defaultHarness": "opencode",
        "defaultPermissionMode": "auto",
        "defaultModel": "anthropic/claude-sonnet-4",
        "onboardingCompleted": True,
        "sharedDir": "./workspaces/_shared",
        "stateFile": "./state/sessions.json",
        "messagesDir": "./state/messages",
        "http": http_cfg,
        "desktop": {
            "mode": "auto",
            "autoInstall": False,
        },
        "push": {
            "enabled": False,
        },
        "memory": {
            "enabled": True,
            "coexistence": "isolated",
            "snapshotMaxChars": 12000,
            "disableClaudeAutoMemory": True,
            "dream": {
                "enabled": False,
                "dailyAt": "03:30",
                "minNewMessages": 4,
            },
            "embedding": {
                "enabled": False,
                "provider": "custom",
            },
        },
        "sessionContext": {
            "autoRotate": False,
            "recentMessages": 16,
            "minRotateTokens": 24000,
            "seedMaxChars": 28000,
            "fallbackTtlSec": 300,
            "showContextStats": True,
            "contextWindowTokens": 300000,
            "autoCompact": False,
            "autoCompactThresholdPct": 75,
        },
        "bots": [
            {
                "id": "assistant",
                "name": "Pebble Assistant",
                "description": "General engineering assistant for UI regression verification",
                "avatar": "pebble-1",
                "color": "#7aaa98",
                "workspace": "./workspaces/assistant",
                "harness": "opencode",
                "model": "anthropic/claude-sonnet-4",
                "permissionMode": "auto",
                "schedules": [
                    {
                        "id": "daily-digest",
                        "name": "Daily Digest",
                        "dailyAt": "09:00",
                        "prompt": "Summarize yesterday's workspace changes.",
                        "mainDelivery": "receipt",
                        "enabled": False,
                    }
                ],
            },
            {
                "id": "coder",
                "name": "Code Reviewer",
                "description": "Focused code review & static analysis bot",
                "avatar": "pebble-3",
                "color": "#5b8def",
                "workspace": "./workspaces/coder",
                "harness": "claude",
                "model": "claude-sonnet-4",
                "permissionMode": "ask",
                "schedules": [
                    {
                        "id": "nightly-audit",
                        "name": "Nightly Audit",
                        "cron": "0 2 * * *",
                        "prompt": "Audit pending diffs for error handling regressions.",
                        "mainDelivery": "none",
                        "enabled": False,
                    }
                ],
            },
        ],
    }


def _seed_workspaces(root: Path, preset: str) -> list[Path]:
    created: list[Path] = []

    readme_assistant = """# Pebble Regression Workspace

Representative workspace fixture seeded by `scripts/regression_seed.py`.

## Verification Checklist

| Area | Viewport / Tier | Status |
| --- | --- | --- |
| Chat Bubbles & Markdown | Wide 1440px / Narrow 390px | Ready |
| Inspector & Bot Info | 320pt Inspector / 375pt Sheet | Ready |
| Settings & Context Stats | Dark / Light | Ready |

```bash
./scripts/ui-regress.sh --auto-sandbox --targets web --routes bot/assistant,settings/general
```
"""

    sample_go = """package sample

import (
\t"context"
\t"fmt"
\t"time"
)

// ProbeResult captures a synthetic health check timing sample.
type ProbeResult struct {
\tTarget    string
\tLatencyMs int64
\tHealthy   bool
}

// RunProbe simulates a fast loopback readiness check for regression previews.
func RunProbe(ctx context.Context, target string) (ProbeResult, error) {
\tstart := time.Now()
\tselect {
\tcase <-ctx.Done():
\t\treturn ProbeResult{}, fmt.Errorf("probe %s cancelled: %w", target, ctx.Err())
\tdefault:
\t\treturn ProbeResult{
\t\t\tTarget:    target,
\t\t\tLatencyMs: time.Since(start).Milliseconds() + 12,
\t\t\tHealthy:   true,
\t\t}, nil
\t}
}
"""

    notes_txt = """Regression Fixture Notes
========================
- Isolated loopback port (never 3789)
- Background auto-rotation, memory dream, and cache probes disabled
- Safe deterministic test content (no user secrets)
"""

    arch_md = """# Stage Architecture Notes

1. Workspace file browser lists relative files under each bot workspace.
2. File preview renders Markdown, source code, and plain text safely.
3. Stage jump cards persist the latest reference in `bot_stage_latest`.
"""

    for bot_id in ("assistant", "coder"):
        ws = root / "workspaces" / bot_id
        for rel, body in (
            ("README.md", readme_assistant),
            ("sample.go", sample_go),
            ("notes.txt", notes_txt),
        ):
            p = ws / rel
            _write_text_file(p, body)
            created.append(p)
        if preset in ("stage", "full"):
            p = ws / "docs" / "architecture.md"
            _write_text_file(p, arch_md)
            created.append(p)

    # Shared USER.md for Settings -> Memory tab.
    user_md = root / "workspaces" / "_shared" / "USER.md"
    _write_text_file(
        user_md,
        "# User Profile (Regression Fixture)\n\n"
        "- Prefer concise, direct responses without filler.\n"
        "- Always verify both light and dark themes on wide and narrow viewports.\n",
    )
    created.append(user_md)
    return created


def _render_memory_item(
    *,
    doc_id: str,
    scope: str,
    bot_id: str,
    kind: str,
    title: str,
    status: str,
    confidence: float,
    pin: bool,
    tags: list[str],
    created_at: str,
    updated_at: str,
    why: str,
    body: str,
) -> str:
    lines = [
        "---",
        f"id: {doc_id}",
        f"scope: {scope}",
    ]
    if bot_id:
        lines.append(f"bot_id: {bot_id}")
    tag_list = ", ".join(tags)
    lines.extend(
        [
            f"kind: {kind}",
            f'title: "{title}"',
            f"status: {status}",
            f"confidence: {confidence}",
            f"pin: {'true' if pin else 'false'}",
            f"tags: [{tag_list}]",
            f'created_at: "{created_at}"',
            f'updated_at: "{updated_at}"',
            "source_author: user",
            f'why: "{why}"',
            "---",
            "",
            body.strip(),
            "",
        ]
    )
    return "\n".join(lines)


def _seed_memory_files_and_db(
    conn: sqlite3.Connection, root: Path, now: datetime
) -> list[dict[str, Any]]:
    workspaces_dir = root / "workspaces"
    created_iso = iso_utc(now - timedelta(days=2))
    updated_iso = iso_utc(now - timedelta(hours=3))

    global_index = (
        "# Global Memory Index\n\n"
        "- [Regression sandbox conventions](items/regression-sandbox-conventions-a1b2.md)\n"
        "- [Client typography tiers](items/client-typography-tiers-c3d4.md)\n"
    )
    bot_index = (
        "# Assistant Memory Index\n\n"
        "- [Assistant response style](items/assistant-response-style-e5f6.md)\n"
    )

    items: list[dict[str, Any]] = [
        {
            "doc_id": "index:global",
            "rel_path": "_shared/memory/MEMORY.md",
            "scope": "global",
            "bot_id": "",
            "doc_type": "index",
            "kind": "index",
            "title": "MEMORY.md",
            "body": global_index.strip(),
            "why": "",
            "tags": [],
            "status": "active",
            "pin": 0,
            "confidence": 0.8,
            "source_author": "user",
            "raw": global_index,
        },
        {
            "doc_id": "mem_a1b2",
            "rel_path": "_shared/memory/items/regression-sandbox-conventions-a1b2.md",
            "scope": "global",
            "bot_id": "",
            "doc_type": "item",
            "kind": "preference",
            "title": "Regression sandbox conventions",
            "body": (
                "Always bind regression sandboxes to 127.0.0.1 on an ephemeral port "
                "outside 3789 and clean up temporary state directories on exit."
            ),
            "why": "Keeps local UI regression isolated from production user state.",
            "tags": ["regression", "sandbox", "isolation"],
            "status": "active",
            "pin": 1,
            "confidence": 0.95,
            "source_author": "user",
        },
        {
            "doc_id": "mem_c3d4",
            "rel_path": "_shared/memory/items/client-typography-tiers-c3d4.md",
            "scope": "global",
            "bot_id": "",
            "doc_type": "item",
            "kind": "decision",
            "title": "Client typography tiers",
            "body": (
                "macOS desktop uses 12/13/14/15/17/20 via AppFont; iOS, iPadOS, and "
                "Android use 12/13/15/16/17/20 via AppFont and PebbleFont."
            ),
            "why": "Ensures visual parity across desktop and mobile native clients.",
            "tags": ["design", "typography", "native"],
            "status": "active",
            "pin": 0,
            "confidence": 0.9,
            "source_author": "user",
        },
        {
            "doc_id": "index:bot:assistant",
            "rel_path": "assistant/memory/MEMORY.md",
            "scope": "bot",
            "bot_id": "assistant",
            "doc_type": "index",
            "kind": "index",
            "title": "MEMORY.md",
            "body": bot_index.strip(),
            "why": "",
            "tags": [],
            "status": "active",
            "pin": 0,
            "confidence": 0.8,
            "source_author": "user",
            "raw": bot_index,
        },
        {
            "doc_id": "mem_e5f6",
            "rel_path": "assistant/memory/items/assistant-response-style-e5f6.md",
            "scope": "bot",
            "bot_id": "assistant",
            "doc_type": "item",
            "kind": "fact",
            "title": "Assistant response style",
            "body": (
                "Keep tables compact for 320pt inspectors and mobile narrow viewports "
                "to prevent horizontal overflow."
            ),
            "why": "Improves narrow viewport legibility during visual reviews.",
            "tags": ["ui", "markdown", "mobile"],
            "status": "active",
            "pin": 1,
            "confidence": 0.88,
            "source_author": "user",
        },
    ]

    for item in items:
        abs_path = workspaces_dir / item["rel_path"]
        if "raw" in item:
            raw_text = item["raw"]
        else:
            raw_text = _render_memory_item(
                doc_id=item["doc_id"],
                scope=item["scope"],
                bot_id=item["bot_id"],
                kind=item["kind"],
                title=item["title"],
                status=item["status"],
                confidence=item["confidence"],
                pin=bool(item["pin"]),
                tags=item["tags"],
                created_at=created_iso,
                updated_at=updated_iso,
                why=item["why"],
                body=item["body"],
            )
        _write_text_file(abs_path, raw_text)
        raw_bytes = abs_path.read_bytes()
        st = abs_path.stat()
        sha = _sha256_bytes(raw_bytes)

        conn.execute(
            """
            INSERT INTO memory_docs(
              doc_id, path, scope, bot_id, doc_type, kind, title, body, why,
              tags_json, status, pin, confidence, valid_from, valid_until,
              superseded_by, source_session, source_author, created_at, updated_at,
              mtime_unix, size, sha256
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', '', '', ?, ?, ?, ?, ?, ?)
            """,
            (
                item["doc_id"],
                item["rel_path"],
                item["scope"],
                item["bot_id"],
                item["doc_type"],
                item["kind"],
                item["title"],
                item["body"],
                item["why"],
                json.dumps(item["tags"]),
                item["status"],
                item["pin"],
                item["confidence"],
                item["source_author"],
                created_iso,
                updated_iso,
                st.st_mtime_ns,
                st.st_size,
                sha,
            ),
        )
        chunk_id = f"{item['doc_id']}#0"
        chunk_text = item["body"]
        chunk_sha = _sha256_bytes(chunk_text.encode("utf-8"))
        tags_str = " ".join(item["tags"])
        conn.execute(
            """
            INSERT INTO memory_chunks(chunk_id, doc_id, chunk_index, heading, start_line, end_line, text, sha256)
            VALUES (?, ?, 0, ?, 1, ?, ?, ?)
            """,
            (
                chunk_id,
                item["doc_id"],
                item["title"],
                max(1, len(chunk_text.splitlines())),
                chunk_text,
                chunk_sha,
            ),
        )
        conn.execute(
            "INSERT INTO memory_fts_uni(chunk_id, doc_id, title, tags, text) VALUES (?, ?, ?, ?, ?)",
            (chunk_id, item["doc_id"], item["title"], tags_str, chunk_text),
        )
        conn.execute(
            "INSERT INTO memory_fts_tri(chunk_id, doc_id, title, tags, text) VALUES (?, ?, ?, ?, ?)",
            (chunk_id, item["doc_id"], item["title"], tags_str, chunk_text),
        )

    return items


def seed_sandbox(
    sandbox_dir: Path,
    port: int,
    preset: str = "full",
    token: str = "",
) -> dict[str, Any]:
    """Create isolated config, workspaces, SQLite state DB, and JSONL message mirror."""
    if preset not in VALID_PRESETS:
        raise ValueError(f"invalid preset {preset!r}, expected one of {VALID_PRESETS}")
    if port == FORBIDDEN_DEFAULT_PORT or not (1 <= port <= 65535):
        raise ValueError(
            f"invalid sandbox port {port}: must be 1..65535 and never {FORBIDDEN_DEFAULT_PORT}"
        )

    root = validate_sandbox_dir(sandbox_dir)
    root.mkdir(parents=True, exist_ok=True)
    (root / "config").mkdir(parents=True, exist_ok=True)
    (root / "state" / "messages").mkdir(parents=True, exist_ok=True)

    cfg = _build_config(port=port, token=token)
    cfg_path = root / "config" / "bots.json"
    cfg_path.write_text(json.dumps(cfg, indent=2) + "\n", encoding="utf-8")

    workspace_files = _seed_workspaces(root, preset)

    db_path = root / "state" / "hub.db"
    if db_path.exists():
        db_path.unlink()

    now = datetime.now(timezone.utc)
    conn = sqlite3.connect(str(db_path))
    try:
        conn.execute("PRAGMA journal_mode=WAL;")
        conn.execute("PRAGMA synchronous=NORMAL;")
        conn.execute("PRAGMA foreign_keys=ON;")
        conn.executescript(SCHEMA_SQL)

        # Mark legacy_imported=1 so internal/state.NewStore never re-imports JSONL mirror.
        conn.execute(
            "INSERT OR REPLACE INTO meta(key, value) VALUES ('legacy_imported', '1')"
        )

        # Sessions
        s_asst_old = "ses_regress_asst_0"
        s_asst_cur = "ses_regress_asst_1"
        s_coder_cur = "ses_regress_coder_1"

        sessions = [
            (
                s_asst_old,
                "assistant",
                "rt_asst_old_01",
                "opencode",
                "anthropic",
                "anthropic/claude-sonnet-4",
                "superseded",
                "Summarize regression checks and latency table",
                "",
                "Rotated after idle prompt cache window expired.",
                4,
                0.0842,
                21400,
                16800,
                1400,
                68400,
                300000,
                iso_utc(now - timedelta(minutes=42)),
                iso_utc(now - timedelta(hours=2)),
                iso_utc(now - timedelta(minutes=42)),
                iso_utc(now - timedelta(minutes=20)),
            ),
            (
                s_asst_cur,
                "assistant",
                "rt_asst_cur_02",
                "opencode",
                "anthropic",
                "anthropic/claude-sonnet-4",
                "active",
                "Check README.md and summarize workspace status",
                "",
                "",
                3,
                0.0528,
                18200,
                14900,
                1200,
                34300,
                300000,
                iso_utc(now - timedelta(minutes=2)),
                iso_utc(now - timedelta(minutes=20)),
                iso_utc(now - timedelta(minutes=2)),
                "",
            ),
            (
                s_coder_cur,
                "coder",
                "rt_coder_cur_01",
                "claude",
                "anthropic",
                "claude-sonnet-4",
                "active",
                "Review sample.go error handling and concurrency",
                "",
                "",
                2,
                0.0315,
                12400,
                9600,
                800,
                22800,
                200000,
                iso_utc(now - timedelta(minutes=8)),
                iso_utc(now - timedelta(minutes=30)),
                iso_utc(now - timedelta(minutes=8)),
                "",
            ),
        ]
        conn.executemany(
            """
            INSERT INTO sessions(
              id, bot_id, runtime_session_id, harness, provider, model, status,
              title, last_error, handoff_note, turn_count, total_cost_usd,
              last_input_tokens, last_cache_read_tokens, last_cache_write_tokens,
              last_context_tokens, last_context_window_tokens, last_cache_touch_at,
              created_at, last_active_at, ended_at
            ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
            """,
            sessions,
        )

        # Rotation metadata (shared between context_rotations table and chat divider)
        rot_created = iso_utc(now - timedelta(minutes=20))
        rot_completed = iso_utc(now - timedelta(minutes=19))
        rot_payload = {
            "id": "rot_regress_1",
            "botId": "assistant",
            "oldSessionId": s_asst_old,
            "newSessionId": s_asst_cur,
            "harness": "opencode",
            "provider": "anthropic",
            "model": "anthropic/claude-sonnet-4",
            "reason": "cache_expired",
            "idleSec": 1320,
            "effectiveTtlSec": 300,
            "hitProb": 0.08,
            "prevContextTokens": 68400,
            "seedMessages": 8,
            "seedChars": 4200,
            "memorySnapshotChars": 1850,
            "estSeedTokens": 19800,
            "actualFirstTurnContextTokens": 21200,
            "savedTokens": 47200,
            "createdAt": rot_created,
            "completedAt": rot_completed,
        }

        stage_ref_asst = {
            "id": "stg_regress_asst_1",
            "kind": "file",
            "title": "README.md",
            "subtitle": "Workspace preview",
            "path": "README.md",
            "createdAt": iso_utc(now - timedelta(minutes=4)),
        }
        stage_ref_coder = {
            "id": "stg_regress_coder_1",
            "kind": "file",
            "title": "sample.go",
            "subtitle": "Go source preview",
            "path": "sample.go",
            "createdAt": iso_utc(now - timedelta(minutes=9)),
        }

        assistant_markdown_reply = (
            "Here is the current regression pipeline overview:\n\n"
            "| Suite | Target | Avg Duration | Status |\n"
            "| --- | --- | ---: | --- |\n"
            "| Go Unit | `make test-fast` | 4.2s | Pass |\n"
            "| Static Native Gate | `make check-native` | 0.4s | Pass |\n"
            "| Web Unit | `make test-web` | 0.6s | Pass |\n"
            "| UI Parallel Capture | `make regress-ui` | 18.5s | Ready |\n\n"
            "Example loopback probe in `sample.go`:\n\n"
            "```go\n"
            "res, err := sample.RunProbe(ctx, \"http://127.0.0.1:41023/healthz\")\n"
            "if err != nil {\n"
            "    return fmt.Errorf(\"sandbox probe failed: %w\", err)\n"
            "}\n"
            "fmt.Printf(\"healthy=%v latency=%dms\\n\", res.Healthy, res.LatencyMs)\n"
            "```\n\n"
            "- Isolated sandbox binds strictly to `127.0.0.1`.\n"
            "- Never reuses port `3789` or real user state directories."
        )

        folded_agent_reply = (
            "Inspected workspace fixtures and validated schema parity.\n\n"
            "- Checked `config/bots.json` loopback settings\n"
            "- Verified `README.md`, `sample.go`, and `notes.txt` exist\n"
            "- Confirmed SQLite FTS5 trigram triggers are active"
        )

        structured_error_text = (
            'Execution failed (turn retryable): opencode failed for bot "assistant": '
            '{"error":{"message":"Upstream rate limit exceeded. Please retry in 15s."}} '
            "(HTTP 429, rate_limit_exceeded)\n"
            "request_id=req_regress_429_demo"
        )

        messages: list[dict[str, Any]] = [
            {
                "msg_uid": "msg_regress_01",
                "session_id": s_asst_old,
                "bot_id": "assistant",
                "turn": 1,
                "role": "user",
                "sender": "web",
                "recipient": "",
                "text": "Summarize the fast regression pipeline and show a probe snippet.",
                "media_json": "[]",
                "stage_json": "",
                "tools_json": "[]",
                "duration_ms": 0,
                "cost_usd": 0.0,
                "input_tokens": 0,
                "output_tokens": 0,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "context_tokens": 0,
                "cache_hit_rate": -1.0,
                "rotation_json": "",
                "created_at": iso_utc(now - timedelta(minutes=45)),
            },
            {
                "msg_uid": "msg_regress_02",
                "session_id": s_asst_old,
                "bot_id": "assistant",
                "turn": 1,
                "role": "assistant",
                "sender": "assistant",
                "recipient": "",
                "text": assistant_markdown_reply,
                "media_json": "[]",
                "stage_json": "",
                "tools_json": json.dumps(["read_file", "grep"]),
                "duration_ms": 2840,
                "cost_usd": 0.0184,
                "input_tokens": 14200,
                "output_tokens": 420,
                "cache_read_tokens": 11600,
                "cache_write_tokens": 800,
                "context_tokens": 26600,
                "cache_hit_rate": 0.8169,
                "rotation_json": "",
                "created_at": iso_utc(now - timedelta(minutes=44)),
            },
            {
                "msg_uid": "msg_regress_03",
                "session_id": s_asst_old,
                "bot_id": "assistant",
                "turn": 1,
                "role": "agent_reply",
                "sender": "assistant",
                "recipient": "",
                "text": folded_agent_reply,
                "media_json": "[]",
                "stage_json": "",
                "tools_json": json.dumps(["read_file", "grep", "bash"]),
                "duration_ms": 1920,
                "cost_usd": 0.0062,
                "input_tokens": 6400,
                "output_tokens": 210,
                "cache_read_tokens": 5200,
                "cache_write_tokens": 0,
                "context_tokens": 26600,
                "cache_hit_rate": 0.8125,
                "rotation_json": "",
                "created_at": iso_utc(now - timedelta(minutes=43)),
            },
            {
                "msg_uid": "msg_regress_04",
                "session_id": s_asst_cur,
                "bot_id": "assistant",
                "turn": 0,
                "role": "context_rotation",
                "sender": "system",
                "recipient": "",
                "text": "Context rotated to a fresh session",
                "media_json": "[]",
                "stage_json": "",
                "tools_json": "[]",
                "duration_ms": 0,
                "cost_usd": 0.0,
                "input_tokens": 0,
                "output_tokens": 0,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "context_tokens": 0,
                "cache_hit_rate": -1.0,
                "rotation_json": json.dumps(rot_payload),
                "created_at": rot_created,
            },
            {
                "msg_uid": "msg_regress_05",
                "session_id": s_asst_cur,
                "bot_id": "assistant",
                "turn": 1,
                "role": "user",
                "sender": "web",
                "recipient": "",
                "text": "Open README.md in the Stage and check whether the previous rate limit cleared.",
                "media_json": "[]",
                "stage_json": "",
                "tools_json": "[]",
                "duration_ms": 0,
                "cost_usd": 0.0,
                "input_tokens": 0,
                "output_tokens": 0,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "context_tokens": 0,
                "cache_hit_rate": -1.0,
                "rotation_json": "",
                "created_at": iso_utc(now - timedelta(minutes=19)),
            },
            {
                "msg_uid": "msg_regress_06",
                "session_id": s_asst_cur,
                "bot_id": "assistant",
                "turn": 1,
                "role": "system",
                "sender": "error",
                "recipient": "",
                "text": structured_error_text,
                "media_json": "[]",
                "stage_json": "",
                "tools_json": "[]",
                "duration_ms": 0,
                "cost_usd": 0.0,
                "input_tokens": 0,
                "output_tokens": 0,
                "cache_read_tokens": 0,
                "cache_write_tokens": 0,
                "context_tokens": 0,
                "cache_hit_rate": -1.0,
                "rotation_json": "",
                "created_at": iso_utc(now - timedelta(minutes=18)),
            },
            {
                "msg_uid": "msg_regress_07",
                "session_id": s_asst_cur,
                "bot_id": "assistant",
                "turn": 2,
                "role": "assistant",
                "sender": "assistant",
                "recipient": "",
                "text": (
                    "The retry succeeded. `README.md`, `sample.go`, and `notes.txt` are ready "
                    "for preview in the workspace Stage, and prompt cache hit rate recovered to **88%**."
                ),
                "media_json": "[]",
                "stage_json": "",
                "tools_json": json.dumps(["read_file", "stage_open"]),
                "duration_ms": 1460,
                "cost_usd": 0.0112,
                "input_tokens": 18200,
                "output_tokens": 185,
                "cache_read_tokens": 14900,
                "cache_write_tokens": 1200,
                "context_tokens": 34300,
                "cache_hit_rate": 0.884,
                "rotation_json": "",
                "created_at": iso_utc(now - timedelta(minutes=5)),
            },
        ]

        if preset in ("stage", "full"):
            messages.append(
                {
                    "msg_uid": "msg_regress_08",
                    "session_id": s_asst_cur,
                    "bot_id": "assistant",
                    "turn": 2,
                    "role": "stage",
                    "sender": "assistant",
                    "recipient": "",
                    "text": "Opened README.md in Stage",
                    "media_json": "[]",
                    "stage_json": json.dumps(stage_ref_asst),
                    "tools_json": "[]",
                    "duration_ms": 0,
                    "cost_usd": 0.0,
                    "input_tokens": 0,
                    "output_tokens": 0,
                    "cache_read_tokens": 0,
                    "cache_write_tokens": 0,
                    "context_tokens": 0,
                    "cache_hit_rate": -1.0,
                    "rotation_json": "",
                    "created_at": iso_utc(now - timedelta(minutes=4)),
                }
            )
            conn.execute(
                "INSERT INTO bot_stage_latest(bot_id, stage_json, updated_at) VALUES (?, ?, ?)",
                ("assistant", json.dumps(stage_ref_asst), stage_ref_asst["createdAt"]),
            )
            conn.execute(
                "INSERT INTO bot_stage_latest(bot_id, stage_json, updated_at) VALUES (?, ?, ?)",
                ("coder", json.dumps(stage_ref_coder), stage_ref_coder["createdAt"]),
            )

        # Coder bot turns
        messages.extend(
            [
                {
                    "msg_uid": "msg_regress_coder_01",
                    "session_id": s_coder_cur,
                    "bot_id": "coder",
                    "turn": 1,
                    "role": "user",
                    "sender": "web",
                    "recipient": "",
                    "text": "Review sample.go for context cancellation and error wrapping.",
                    "media_json": "[]",
                    "stage_json": "",
                    "tools_json": "[]",
                    "duration_ms": 0,
                    "cost_usd": 0.0,
                    "input_tokens": 0,
                    "output_tokens": 0,
                    "cache_read_tokens": 0,
                    "cache_write_tokens": 0,
                    "context_tokens": 0,
                    "cache_hit_rate": -1.0,
                    "rotation_json": "",
                    "created_at": iso_utc(now - timedelta(minutes=12)),
                },
                {
                    "msg_uid": "msg_regress_coder_02",
                    "session_id": s_coder_cur,
                    "bot_id": "coder",
                    "turn": 1,
                    "role": "assistant",
                    "sender": "coder",
                    "recipient": "",
                    "text": (
                        "Reviewed `sample.go`:\n\n"
                        "- Context cancellation is propagated with `%w`.\n"
                        "- No background goroutines are leaked.\n\n"
                        "```go\n"
                        "if err := ctx.Err(); err != nil {\n"
                        "    return ProbeResult{}, err\n"
                        "}\n"
                        "```"
                    ),
                    "media_json": "[]",
                    "stage_json": "",
                    "tools_json": json.dumps(["read_file"]),
                    "duration_ms": 1150,
                    "cost_usd": 0.0098,
                    "input_tokens": 12400,
                    "output_tokens": 160,
                    "cache_read_tokens": 9600,
                    "cache_write_tokens": 800,
                    "context_tokens": 22800,
                    "cache_hit_rate": 0.7742,
                    "rotation_json": "",
                    "created_at": iso_utc(now - timedelta(minutes=10)),
                },
            ]
        )

        for m in messages:
            conn.execute(
                """
                INSERT INTO messages(
                  msg_uid, session_id, bot_id, turn, role, sender, recipient, text,
                  media_json, stage_json, tools_json, duration_ms, cost_usd,
                  input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
                  context_tokens, cache_hit_rate, rotation_json, created_at,
                  client_msg_id, origin_host
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', '')
                """,
                (
                    m["msg_uid"],
                    m["session_id"],
                    m["bot_id"],
                    m["turn"],
                    m["role"],
                    m["sender"],
                    m["recipient"],
                    m["text"],
                    m["media_json"],
                    m["stage_json"],
                    m["tools_json"],
                    m["duration_ms"],
                    m["cost_usd"],
                    m["input_tokens"],
                    m["output_tokens"],
                    m["cache_read_tokens"],
                    m["cache_write_tokens"],
                    m["context_tokens"],
                    m["cache_hit_rate"],
                    m["rotation_json"],
                    m["created_at"],
                ),
            )

        # Write matching JSONL mirror files under state/messages/<bot>.jsonl
        by_bot: dict[str, list[dict[str, Any]]] = {}
        for m in messages:
            by_bot.setdefault(m["bot_id"], []).append(m)
        for bot_id, bot_msgs in by_bot.items():
            jsonl_lines: list[str] = []
            for m in bot_msgs:
                entry: dict[str, Any] = {
                    "id": m["msg_uid"],
                    "botId": m["bot_id"],
                    "role": m["role"],
                    "text": m["text"],
                    "sessionId": m["session_id"],
                    "turn": m["turn"],
                    "createdAt": m["created_at"],
                }
                if m["sender"]:
                    entry["from"] = m["sender"]
                if m["recipient"]:
                    entry["to"] = m["recipient"]
                if m["stage_json"]:
                    entry["stage"] = json.loads(m["stage_json"])
                tools = json.loads(m["tools_json"])
                if tools:
                    entry["tools"] = tools
                if m["duration_ms"]:
                    entry["durationMs"] = m["duration_ms"]
                if m["cost_usd"]:
                    entry["costUsd"] = m["cost_usd"]
                if m["input_tokens"]:
                    entry["inputTokens"] = m["input_tokens"]
                if m["output_tokens"]:
                    entry["outputTokens"] = m["output_tokens"]
                if m["cache_read_tokens"]:
                    entry["cacheReadTokens"] = m["cache_read_tokens"]
                if m["cache_write_tokens"]:
                    entry["cacheWriteTokens"] = m["cache_write_tokens"]
                if m["context_tokens"]:
                    entry["contextTokens"] = m["context_tokens"]
                if m["cache_hit_rate"] >= 0:
                    entry["cacheHitRate"] = m["cache_hit_rate"]
                if m["rotation_json"]:
                    entry["rotation"] = json.loads(m["rotation_json"])
                jsonl_lines.append(json.dumps(entry, ensure_ascii=False))
            _write_text_file(
                root / "state" / "messages" / f"{bot_id}.jsonl",
                "\n".join(jsonl_lines) + "\n",
            )

        # Tasks & routine runs (use terminal completed status so startup settlement does not mutate them)
        if preset in ("settings", "stage", "full"):
            t_created = iso_utc(now - timedelta(hours=1, minutes=5))
            t_started = iso_utc(now - timedelta(hours=1, minutes=4))
            t_finished = iso_utc(now - timedelta(hours=1, minutes=2))
            conn.execute(
                """
                INSERT INTO bot_tasks(
                  id, bot_id, kind, title, prompt, status, device_id, harness, model,
                  permission_mode, workdir, workspace_id, isolation, worktree_branch,
                  worktree_path, checkpoint_ref, delivery, depends_on_json, parent_task_id,
                  routine_id, routine_name, trigger, slot_key, runtime_session_id,
                  output, error, tools_json, duration_ms, cost_usd, input_tokens,
                  output_tokens, created_at, started_at, finished_at, injected_at
                ) VALUES (
                  ?, 'assistant', 'worker', 'Verify workspace fixtures',
                  'Check README.md and sample.go integrity.', 'completed', 'local',
                  'opencode', 'anthropic/claude-sonnet-4', 'auto', ?, '', 'current',
                  '', '', '', 'receipt', '[]', '', '', '', 'manual', '', 'rt_tsk_01',
                  'All 3 workspace fixtures verified with 0 errors.', '',
                  '["read_file","bash"]', 3420, 0.0085, 5200, 140, ?, ?, ?, ?
                )
                """,
                (
                    "tsk_regress_worker_1",
                    str(root / "workspaces" / "assistant"),
                    t_created,
                    t_started,
                    t_finished,
                    t_finished,
                ),
            )
            conn.execute(
                """
                INSERT INTO bot_task_events(task_id, bot_id, event_type, payload_json, created_at)
                VALUES (?, 'assistant', 'status', '{"status":"running"}', ?)
                """,
                ("tsk_regress_worker_1", t_started),
            )
            conn.execute(
                """
                INSERT INTO bot_task_events(task_id, bot_id, event_type, payload_json, created_at)
                VALUES (?, 'assistant', 'status', '{"status":"completed"}', ?)
                """,
                ("tsk_regress_worker_1", t_finished),
            )

            r_start = iso_utc(now - timedelta(hours=6))
            r_end = iso_utc(now - timedelta(hours=5, minutes=59))
            conn.execute(
                """
                INSERT INTO routine_runs(
                  id, bot_id, routine_id, routine_name, trigger, status, delivery,
                  model, output, error, duration_ms, cost_usd, input_tokens,
                  output_tokens, started_at, finished_at, injected_at, slot_key
                ) VALUES (
                  'run_regress_digest_1', 'assistant', 'daily-digest', 'Daily Digest',
                  'schedule', 'ok', 'receipt', 'anthropic/claude-sonnet-4',
                  'Daily digest complete: 2 active bots, 0 unresolved alerts.', '',
                  2150, 0.0061, 4100, 120, ?, ?, ?, 'daily:2026-11-30'
                )
                """,
                (r_start, r_end, r_end),
            )
            conn.execute(
                """
                INSERT INTO routine_runs(
                  id, bot_id, routine_id, routine_name, trigger, status, delivery,
                  model, output, error, duration_ms, cost_usd, input_tokens,
                  output_tokens, started_at, finished_at, injected_at, slot_key
                ) VALUES (
                  'run_regress_audit_1', 'coder', 'nightly-audit', 'Nightly Audit',
                  'schedule', 'ok', 'none', 'claude-sonnet-4',
                  'Static audit passed with 0 warnings.', '',
                  1840, 0.0049, 3200, 95, ?, ?, ?, 'cron:2026-11-30T02:00'
                )
                """,
                (r_start, r_end, r_end),
            )

        # Context stats, rotations, cache windows & memory items
        seeded_memories: list[dict[str, Any]] = []
        if preset in ("settings", "full"):
            conn.executemany(
                """
                INSERT INTO cache_window_profiles(
                  profile_key, harness, provider, model, status,
                  lower_bound_sec, upper_bound_sec, estimated_ttl_sec,
                  confidence, sample_count, last_probed_at, last_observed_at, updated_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                [
                    (
                        "opencode|anthropic|claude-sonnet-4",
                        "opencode",
                        "anthropic",
                        "claude-sonnet-4",
                        "probed",
                        270,
                        330,
                        300,
                        0.92,
                        18,
                        iso_utc(now - timedelta(hours=12)),
                        iso_utc(now - timedelta(minutes=5)),
                        iso_utc(now - timedelta(minutes=5)),
                    ),
                    (
                        "claude|anthropic|claude-sonnet-4",
                        "claude",
                        "anthropic",
                        "claude-sonnet-4",
                        "learning",
                        240,
                        360,
                        300,
                        0.78,
                        9,
                        "",
                        iso_utc(now - timedelta(minutes=10)),
                        iso_utc(now - timedelta(minutes=10)),
                    ),
                ],
            )

            obs_rows = [
                ("opencode|anthropic|claude-sonnet-4", "assistant", "opencode", "anthropic", "claude-sonnet-4", "passive", 45, 1, 34300, 14900, 1200, iso_utc(now - timedelta(minutes=5))),
                ("opencode|anthropic|claude-sonnet-4", "assistant", "opencode", "anthropic", "claude-sonnet-4", "passive", 120, 1, 29800, 13400, 600, iso_utc(now - timedelta(minutes=18))),
                ("opencode|anthropic|claude-sonnet-4", "assistant", "opencode", "anthropic", "claude-sonnet-4", "passive", 190, 1, 26600, 11600, 800, iso_utc(now - timedelta(minutes=44))),
                ("opencode|anthropic|claude-sonnet-4", "assistant", "opencode", "anthropic", "claude-sonnet-4", "passive", 410, 0, 68400, 0, 18400, iso_utc(now - timedelta(hours=3))),
                ("claude|anthropic|claude-sonnet-4", "coder", "claude", "anthropic", "claude-sonnet-4", "passive", 85, 1, 22800, 9600, 800, iso_utc(now - timedelta(minutes=10))),
                ("claude|anthropic|claude-sonnet-4", "coder", "claude", "anthropic", "claude-sonnet-4", "passive", 150, 1, 20400, 8900, 500, iso_utc(now - timedelta(hours=1))),
            ]
            conn.executemany(
                """
                INSERT INTO cache_window_observations(
                  profile_key, bot_id, harness, provider, model, source,
                  idle_sec, hit, context_tokens, cache_read_tokens, cache_write_tokens, created_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                obs_rows,
            )

            rot2_created = iso_utc(now - timedelta(days=1, hours=2))
            rot2_completed = iso_utc(now - timedelta(days=1, hours=1, minutes=59))
            conn.executemany(
                """
                INSERT INTO context_rotations(
                  id, bot_id, old_session_id, new_session_id, harness, provider, model,
                  reason, idle_sec, effective_ttl_sec, hit_prob, prev_context_tokens,
                  seed_messages, seed_chars, memory_snapshot_chars, est_seed_tokens,
                  actual_first_turn_context_tokens, saved_tokens, divider_msg_uid,
                  created_at, completed_at
                ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                """,
                [
                    (
                        rot_payload["id"],
                        rot_payload["botId"],
                        rot_payload["oldSessionId"],
                        rot_payload["newSessionId"],
                        rot_payload["harness"],
                        rot_payload["provider"],
                        rot_payload["model"],
                        rot_payload["reason"],
                        rot_payload["idleSec"],
                        rot_payload["effectiveTtlSec"],
                        rot_payload["hitProb"],
                        rot_payload["prevContextTokens"],
                        rot_payload["seedMessages"],
                        rot_payload["seedChars"],
                        rot_payload["memorySnapshotChars"],
                        rot_payload["estSeedTokens"],
                        rot_payload["actualFirstTurnContextTokens"],
                        rot_payload["savedTokens"],
                        "msg_regress_04",
                        rot_created,
                        rot_completed,
                    ),
                    (
                        "rot_regress_2",
                        "coder",
                        "ses_regress_coder_0",
                        s_coder_cur,
                        "claude",
                        "anthropic",
                        "claude-sonnet-4",
                        "cache_expired",
                        960,
                        300,
                        0.12,
                        54200,
                        6,
                        3100,
                        1200,
                        17400,
                        18600,
                        35600,
                        "",
                        rot2_created,
                        rot2_completed,
                    ),
                ],
            )

            seeded_memories = _seed_memory_files_and_db(conn, root, now)

        conn.commit()
    finally:
        conn.close()

    return {
        "dir": str(root),
        "port": port,
        "preset": preset,
        "configPath": str(cfg_path),
        "dbPath": str(db_path),
        "workspaceFiles": len(workspace_files),
        "messagesCount": len(messages),
        "memoryDocsCount": len(seeded_memories),
    }


def normalize_route(route: str) -> tuple[str, list[tuple[str, str]]]:
    cleaned = route.strip()
    if cleaned.startswith("#/"):
        cleaned = cleaned[2:]
    elif cleaned.startswith("#"):
        cleaned = cleaned[1:]
    if cleaned.startswith("pebble://"):
        cleaned = cleaned[len("pebble://") :]
    cleaned = cleaned.lstrip("/")

    if "?" in cleaned:
        path_part, query_part = cleaned.split("?", 1)
        params = urllib.parse.parse_qsl(query_part, keep_blank_values=False)
    else:
        path_part = cleaned
        params = []
    return path_part.strip("/"), params


def build_route_url(
    platform: str,
    base_url: str,
    route: str,
    theme: str = "",
    lang: str = "",
) -> str:
    """Build unified Web (#/) or Native (pebble://) route URL.

    Security invariant: NEVER places auth tokens in Web URLs/hashes.
    """
    path_part, existing_params = normalize_route(route)
    filtered = [
        (k, v)
        for (k, v) in existing_params
        if k.lower() not in ("theme", "lang", "token")
    ]
    if theme:
        filtered.append(("theme", theme))
    if lang:
        filtered.append(("lang", lang))

    query = urllib.parse.urlencode(filtered)
    suffix = f"?{query}" if query else ""

    if platform == "web":
        route_path = path_part or "chat"
        return f"{base_url.rstrip('/')}/#/{route_path}{suffix}"

    # Native platforms (macos, ios, ipad, android) use pebble:// deep links.
    if path_part == "chat":
        native_path = "close-settings"
    else:
        native_path = path_part or "close-settings"
    return f"pebble://{native_path}{suffix}"


def build_web_hash(route: str, theme: str = "", lang: str = "") -> str:
    """Return only the #/... fragment (never includes token)."""
    full = build_route_url("web", "http://127.0.0.1", route, theme=theme, lang=lang)
    return full.split("http://127.0.0.1/", 1)[1]


def build_connect_url(base_url: str, token: str = "") -> str:
    params = [("link", base_url.rstrip("/"))]
    if token:
        params.append(("token", token))
    return "pebble://connect?" + urllib.parse.urlencode(params)


def validate_png(path: Path) -> tuple[bool, int, str]:
    """Verify screenshot exists, is >1KB, and has valid PNG signature."""
    if not path.exists():
        return False, 0, "file missing"
    size = path.stat().st_size
    if size <= MIN_PNG_BYTES:
        return False, size, f"file too small ({size} bytes <= {MIN_PNG_BYTES})"
    with path.open("rb") as f:
        head = f.read(len(PNG_MAGIC))
    if head != PNG_MAGIC:
        return False, size, "invalid PNG magic header"
    return True, size, ""


def detect_booted_simulator(kind: str, simctl_json: str | None = None) -> str:
    """Return UDID of the first booted iPhone or iPad simulator, or empty string."""
    kind_norm = kind.strip().lower()
    if kind_norm not in ("iphone", "ipad"):
        raise ValueError(f"unsupported simulator kind: {kind!r}")
    if simctl_json is None:
        proc = subprocess.run(
            ["xcrun", "simctl", "list", "devices", "booted", "-j"],
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode != 0:
            return ""
        simctl_json = proc.stdout

    try:
        data = json.loads(simctl_json)
    except json.JSONDecodeError:
        return ""

    devices_map = data.get("devices", {})
    if not isinstance(devices_map, dict):
        return ""
    for runtime in sorted(devices_map.keys(), reverse=True):
        devs = devices_map.get(runtime) or []
        for dev in devs:
            if not isinstance(dev, dict):
                continue
            if dev.get("state") != "Booted":
                continue
            name = str(dev.get("name", "")).lower()
            if kind_norm == "ipad" and "ipad" in name:
                return str(dev.get("udid", ""))
            if kind_norm == "iphone" and "iphone" in name:
                return str(dev.get("udid", ""))
    return ""


def parse_agent_desktop_window_ids(raw_json: str) -> list[str]:
    """Parse window IDs from agent-desktop list-windows JSON output."""
    text = raw_json.strip()
    if not text:
        return []
    try:
        parsed = json.loads(text)
    except json.JSONDecodeError:
        return []

    windows: list[Any] = []
    if isinstance(parsed, list):
        windows = parsed
    elif isinstance(parsed, dict):
        if isinstance(parsed.get("data"), dict) and isinstance(
            parsed["data"].get("windows"), list
        ):
            windows = parsed["data"]["windows"]
        elif isinstance(parsed.get("windows"), list):
            windows = parsed["windows"]

    out: list[str] = []
    for win in windows:
        if not isinstance(win, dict):
            continue
        wid = win.get("id") or win.get("window_id") or win.get("windowId")
        if wid is not None and str(wid).strip():
            out.append(str(wid).strip())
    return sorted(set(out))


PLATFORM_LABELS = {
    "macos": "macOS",
    "ipad": "iPadOS",
    "ios": "iOS",
    "android": "Android",
    "web": "Web",
    "wails": "Wails Desktop",
}

PLATFORM_FONT_TIERS = {
    "macos": "macOS 桌面 6 档（`12 / 13 / 14 / 15 / 17 / 20`，`AppFont`）",
    "ipad": "iPadOS 移动 6 档（`12 / 13 / 15 / 16 / 17 / 20`，`AppFont`）",
    "ios": "iOS 移动 6 档（`12 / 13 / 15 / 16 / 17 / 20`，`AppFont`）",
    "android": "Android 移动 6 档（`12 / 13 / 15 / 16 / 17 / 20`，`PebbleFont`）",
    "web": "Web CSS Design Tokens（`web/src/styles/tokens.css`）",
    "wails": "Wails WebView（`web/src/styles/tokens.css` + `macShell.ts`）",
}

CANONICAL_PLATFORM_ORDER = ("macos", "ipad", "ios", "android", "web", "wails")


def _theme_label(theme: str) -> str:
    return {"dark": "深色", "light": "浅色", "system": "跟随系统"}.get(theme, theme)


def generate_gallery_markdown(meta: dict[str, Any]) -> str:
    """Render a UI regression gallery Markdown document per docs/rules/visual-regression.md §4.

    Rules enforced:
    - Top metadata header (sandbox port, font tiers, covered routes/themes, cleanup status).
    - Plain Markdown images `![caption](/abs/path.png)` — NEVER `carousel` code blocks.
    - macOS vs iPadOS side-by-side comparison section with adjacent same-route/same-theme ordering.
    - Explicit skipped / failed items section with reasons.
    """
    sandbox_url = str(meta.get("url", ""))
    parsed = urllib.parse.urlparse(sandbox_url)
    port_str = str(parsed.port or meta.get("port") or "unknown")
    routes = list(meta.get("routes") or [])
    themes = list(meta.get("themes") or [])
    lang = str(meta.get("lang") or "zh-CN")
    cleanup_status = str(meta.get("cleanupStatus") or "待确认")
    generated_at = str(meta.get("generatedAt") or iso_utc(datetime.now(timezone.utc)))
    results_by_target: dict[str, dict[str, Any]] = {}
    for entry in meta.get("targets") or []:
        t = str(entry.get("target", "")).lower()
        if t:
            results_by_target[t] = entry

    requested_targets = [
        t for t in CANONICAL_PLATFORM_ORDER if t in results_by_target
    ] + [t for t in results_by_target if t not in CANONICAL_PLATFORM_ORDER]

    font_tiers = [
        PLATFORM_FONT_TIERS[t] for t in requested_targets if t in PLATFORM_FONT_TIERS
    ]

    lines: list[str] = [
        "# UI 视觉回归截图画廊报告",
        "",
        "## 元数据",
        "",
        f"- **生成时间**：`{generated_at}`",
        f"- **隔离测试服务**：`{sandbox_url}`（端口 `{port_str}`）",
        f"- **字号档位**：{'；'.join(font_tiers) if font_tiers else '按各端规范'}",
        f"- **覆盖路由**：{', '.join(f'`{r}`' for r in routes) if routes else '未指定'}",
        f"- **覆盖主题 / 语言**：{', '.join(f'`{th}`' for th in themes)} / `{lang}`",
        f"- **清理状态**：{cleanup_status}",
        "",
    ]

    # macOS vs iPadOS side-by-side comparison section (adjacent ordering per §4.4)
    macos_res = results_by_target.get("macos")
    ipad_res = results_by_target.get("ipad")
    if macos_res and ipad_res:
        mac_valid = {
            (c.get("route", ""), c.get("theme", "")): c
            for c in (macos_res.get("captures") or [])
            if c.get("valid")
        }
        ipad_valid = {
            (c.get("route", ""), c.get("theme", "")): c
            for c in (ipad_res.get("captures") or [])
            if c.get("valid")
        }
        shared_pairs = [
            (r, th)
            for r in routes
            for th in themes
            if (r, th) in mac_valid and (r, th) in ipad_valid
        ]
        # Include any additional matching pairs not listed in routes/themes
        for key in mac_valid:
            if key in ipad_valid and key not in shared_pairs:
                shared_pairs.append(key)

        if shared_pairs:
            lines.extend(["## 跨端并排对比（macOS vs iPadOS）", ""])
            for route, theme in shared_pairs:
                mc = mac_valid[(route, theme)]
                ic = ipad_valid[(route, theme)]
                th_zh = _theme_label(theme)
                lines.append(f"### `{route}`（{th_zh}）")
                lines.append("")
                lines.append(f"![macOS — {route}（{th_zh}）]({mc['path']})")
                lines.append(f"![iPadOS — {route}（{th_zh}）]({ic['path']})")
                lines.append("")

    skipped_notes: list[str] = []

    for target in requested_targets:
        res = results_by_target[target]
        label = PLATFORM_LABELS.get(target, target)
        status = str(res.get("status", "skipped"))
        reason = str(res.get("reason", "")).strip()
        captures = list(res.get("captures") or [])
        valid_caps = [c for c in captures if c.get("valid")]
        invalid_caps = [c for c in captures if not c.get("valid")]

        lines.append(f"## {label}")
        lines.append("")
        if not valid_caps:
            skip_msg = reason or "未产出有效截图"
            lines.append(f"> 已跳过：{skip_msg}")
            lines.append("")
            skipped_notes.append(f"- **{label}**：{skip_msg}")
            continue

        for cap in valid_caps:
            route = str(cap.get("route", ""))
            theme = str(cap.get("theme", ""))
            viewport = str(cap.get("viewport", "")).strip()
            th_zh = _theme_label(theme)
            vp_suffix = f" · {viewport}" if viewport else ""
            caption = f"{label} — {route}（{th_zh}{vp_suffix}）"
            lines.append(f"![{caption}]({cap['path']})")
        lines.append("")

        if status != "ok" and reason:
            skipped_notes.append(f"- **{label}**：{reason}")
        for bad in invalid_caps:
            b_route = bad.get("route", "")
            b_theme = bad.get("theme", "")
            b_vp = bad.get("viewport", "")
            b_err = bad.get("error", "invalid PNG")
            vp_note = f" / {b_vp}" if b_vp else ""
            skipped_notes.append(
                f"- **{label}**（`{b_route}` / `{b_theme}`{vp_note}）：{b_err}"
            )

    lines.append("## 未覆盖 / 跳过项")
    lines.append("")
    if skipped_notes:
        lines.extend(skipped_notes)
    else:
        lines.append("- 无（本次请求的全部目标端与状态均已生成有效截图）。")
    lines.append("")

    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Pebble regression sandbox & gallery helper")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_port = sub.add_parser("free-port", help="Allocate a free 127.0.0.1 port (!= 3789)")
    p_port.add_argument("--host", default="127.0.0.1")

    p_tok = sub.add_parser("gen-token", help="Generate an ephemeral regression API token")
    p_tok.add_argument("--prefix", default="regress_")

    p_wait = sub.add_parser("wait-port-free", help="Wait until TCP port stops accepting connections")
    p_wait.add_argument("--host", default="127.0.0.1")
    p_wait.add_argument("--port", type=int, required=True)
    p_wait.add_argument("--timeout", type=float, default=5.0)

    p_seed = sub.add_parser("seed", help="Seed isolated config, workspaces, SQLite DB, and messages")
    p_seed.add_argument("--dir", required=True)
    p_seed.add_argument("--port", type=int, required=True)
    p_seed.add_argument("--preset", default="full", choices=VALID_PRESETS)
    p_seed.add_argument("--token", default="")

    p_route = sub.add_parser("route-url", help="Build unified Web or Native route URL")
    p_route.add_argument("--platform", required=True, choices=("web", "macos", "ios", "ipad", "android"))
    p_route.add_argument("--base-url", required=True)
    p_route.add_argument("--route", required=True)
    p_route.add_argument("--theme", default="")
    p_route.add_argument("--lang", default="")
    p_route.add_argument("--hash-only", action="store_true")

    p_conn = sub.add_parser("connect-url", help="Build native pebble://connect deep link")
    p_conn.add_argument("--base-url", required=True)
    p_conn.add_argument("--token", default="")

    p_sim = sub.add_parser("detect-sim", help="Detect first booted iPhone or iPad simulator UDID")
    p_sim.add_argument("--kind", required=True, choices=("iphone", "ipad"))

    sub.add_parser("window-ids", help="Extract window IDs from agent-desktop list-windows JSON on stdin")

    p_png = sub.add_parser("check-png", help="Verify PNG file exists, >1KB, and has valid header")
    p_png.add_argument("path")

    p_gal = sub.add_parser("generate-gallery", help="Generate Markdown gallery report from run JSON")
    p_gal.add_argument("--meta", required=True)
    p_gal.add_argument("--out", required=True)

    args = parser.parse_args(argv)

    if args.cmd == "free-port":
        print(pick_free_port(args.host))
        return 0
    if args.cmd == "gen-token":
        print(f"{args.prefix}{secrets.token_hex(12)}")
        return 0
    if args.cmd == "wait-port-free":
        ok = wait_port_free(args.port, host=args.host, timeout=args.timeout)
        return 0 if ok else 1
    if args.cmd == "seed":
        summary = seed_sandbox(
            sandbox_dir=Path(args.dir),
            port=args.port,
            preset=args.preset,
            token=args.token,
        )
        print(json.dumps(summary))
        return 0
    if args.cmd == "route-url":
        if args.hash_only and args.platform == "web":
            print(build_web_hash(args.route, theme=args.theme, lang=args.lang))
        else:
            print(
                build_route_url(
                    args.platform,
                    args.base_url,
                    args.route,
                    theme=args.theme,
                    lang=args.lang,
                )
            )
        return 0
    if args.cmd == "connect-url":
        print(build_connect_url(args.base_url, token=args.token))
        return 0
    if args.cmd == "detect-sim":
        print(detect_booted_simulator(args.kind))
        return 0
    if args.cmd == "window-ids":
        for wid in parse_agent_desktop_window_ids(sys.stdin.read()):
            print(wid)
        return 0
    if args.cmd == "check-png":
        ok, size, err = validate_png(Path(args.path))
        print(json.dumps({"valid": ok, "bytes": size, "error": err}))
        return 0 if ok else 1
    if args.cmd == "generate-gallery":
        meta_data = json.loads(Path(args.meta).read_text(encoding="utf-8"))
        md = generate_gallery_markdown(meta_data)
        out_path = Path(args.out)
        out_path.parent.mkdir(parents=True, exist_ok=True)
        out_path.write_text(md, encoding="utf-8")
        print(str(out_path.resolve()))
        return 0

    return 2


if __name__ == "__main__":
    raise SystemExit(main())
