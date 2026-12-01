#!/usr/bin/env python3
"""Unit and end-to-end smoke tests for regression sandbox, seeder, and gallery tools."""

from __future__ import annotations

import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import unittest
import urllib.error
import urllib.request
from pathlib import Path

SCRIPTS_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPTS_DIR.parent
sys.path.insert(0, str(SCRIPTS_DIR))

import regression_seed as rs  # noqa: E402


def _write_fake_png(path: Path, size: int = 2048) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    payload = rs.PNG_MAGIC + (b"\x00" * max(0, size - len(rs.PNG_MAGIC)))
    path.write_bytes(payload)
    return path


class RegressionSeedTests(unittest.TestCase):
    def test_pick_free_port_avoids_default_and_non_loopback(self) -> None:
        port = rs.pick_free_port("127.0.0.1")
        self.assertGreater(port, 1024)
        self.assertLessEqual(port, 65535)
        self.assertNotEqual(port, rs.FORBIDDEN_DEFAULT_PORT)

        with self.assertRaises(ValueError):
            rs.pick_free_port("0.0.0.0")

    def test_seed_rejects_default_port_and_repo_root(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            with self.assertRaises(ValueError):
                rs.seed_sandbox(Path(td), port=3789, preset="full")

        with self.assertRaises(ValueError):
            rs.seed_sandbox(REPO_ROOT, port=41234, preset="full")

    def test_seed_full_preset_schema_and_fixtures(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            port = rs.pick_free_port()
            summary = rs.seed_sandbox(root, port=port, preset="full", token="tok_test_123")
            self.assertEqual(summary["port"], port)
            self.assertGreaterEqual(summary["messagesCount"], 9)
            self.assertGreaterEqual(summary["memoryDocsCount"], 5)

            # Verify config/bots.json structure and disabled background jobs
            cfg = json.loads((root / "config" / "bots.json").read_text(encoding="utf-8"))
            self.assertEqual(cfg["http"]["host"], "127.0.0.1")
            self.assertEqual(cfg["http"]["port"], port)
            self.assertEqual(cfg["http"]["apiToken"], "tok_test_123")
            self.assertTrue(cfg["onboardingCompleted"])
            self.assertFalse(cfg["sessionContext"]["autoRotate"])
            self.assertFalse(cfg["sessionContext"]["autoCompact"])
            self.assertTrue(cfg["sessionContext"]["showContextStats"])
            self.assertFalse(cfg["memory"]["dream"]["enabled"])
            self.assertFalse(cfg["memory"]["embedding"]["enabled"])
            self.assertFalse(cfg["push"]["enabled"])
            self.assertFalse(cfg["desktop"]["autoInstall"])

            bot_ids = [b["id"] for b in cfg["bots"]]
            self.assertEqual(bot_ids, ["assistant", "coder"])
            for bot in cfg["bots"]:
                for sched in bot.get("schedules", []):
                    self.assertFalse(sched["enabled"])

            # Verify workspace fixtures and memory files
            for bot_id in ("assistant", "coder"):
                ws = root / "workspaces" / bot_id
                self.assertTrue((ws / "README.md").is_file())
                self.assertTrue((ws / "sample.go").is_file())
                self.assertTrue((ws / "notes.txt").is_file())
                self.assertTrue((ws / "docs" / "architecture.md").is_file())
            self.assertTrue((root / "workspaces" / "_shared" / "USER.md").is_file())
            self.assertTrue(
                (root / "workspaces" / "_shared" / "memory" / "MEMORY.md").is_file()
            )

            # Verify SQLite integrity, tables, columns, FTS triggers, and seeded rows
            conn = sqlite3.connect(str(root / "state" / "hub.db"))
            try:
                integrity = conn.execute("PRAGMA integrity_check").fetchone()[0]
                self.assertEqual(integrity, "ok")

                legacy_flag = conn.execute(
                    "SELECT value FROM meta WHERE key = 'legacy_imported'"
                ).fetchone()[0]
                self.assertEqual(legacy_flag, "1")

                msg_cols = {
                    row[1] for row in conn.execute("PRAGMA table_info(messages)").fetchall()
                }
                self.assertTrue(
                    {
                        "msg_uid",
                        "session_id",
                        "bot_id",
                        "role",
                        "sender",
                        "stage_json",
                        "tools_json",
                        "cache_hit_rate",
                        "rotation_json",
                        "client_msg_id",
                        "origin_host",
                    }.issubset(msg_cols)
                )

                roles = {
                    r[0]
                    for r in conn.execute(
                        "SELECT DISTINCT role FROM messages WHERE bot_id = 'assistant'"
                    ).fetchall()
                }
                self.assertTrue(
                    {"user", "assistant", "agent_reply", "context_rotation", "system", "stage"}.issubset(
                        roles
                    )
                )

                err_row = conn.execute(
                    "SELECT text FROM messages WHERE role = 'system' AND sender = 'error'"
                ).fetchone()
                self.assertIsNotNone(err_row)
                self.assertIn("HTTP 429", err_row[0])

                # FTS5 trigger populated messages_fts
                fts_hits = conn.execute(
                    "SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH '\"sandbox\"'"
                ).fetchone()[0]
                self.assertGreaterEqual(fts_hits, 1)

                # Tasks, routines, context stats, cache windows, stage, and memory
                self.assertGreaterEqual(
                    conn.execute(
                        "SELECT COUNT(*) FROM bot_tasks WHERE status = 'completed'"
                    ).fetchone()[0],
                    1,
                )
                self.assertGreaterEqual(
                    conn.execute("SELECT COUNT(*) FROM routine_runs").fetchone()[0], 2
                )
                self.assertGreaterEqual(
                    conn.execute("SELECT COUNT(*) FROM cache_window_profiles").fetchone()[0],
                    2,
                )
                self.assertGreaterEqual(
                    conn.execute(
                        "SELECT COUNT(*) FROM cache_window_observations"
                    ).fetchone()[0],
                    6,
                )
                self.assertGreaterEqual(
                    conn.execute("SELECT COUNT(*) FROM context_rotations").fetchone()[0],
                    2,
                )
                self.assertGreaterEqual(
                    conn.execute("SELECT COUNT(*) FROM bot_stage_latest").fetchone()[0],
                    2,
                )
                self.assertGreaterEqual(
                    conn.execute("SELECT COUNT(*) FROM memory_docs").fetchone()[0], 5
                )
                self.assertGreaterEqual(
                    conn.execute("SELECT COUNT(*) FROM memory_fts_uni").fetchone()[0], 5
                )
            finally:
                conn.close()

            # Verify JSONL mirror files
            jsonl_lines = [
                json.loads(line)
                for line in (root / "state" / "messages" / "assistant.jsonl")
                .read_text(encoding="utf-8")
                .splitlines()
                if line.strip()
            ]
            self.assertGreaterEqual(len(jsonl_lines), 7)

    def test_all_presets_seed_cleanly(self) -> None:
        for preset in rs.VALID_PRESETS:
            with tempfile.TemporaryDirectory() as td:
                port = rs.pick_free_port()
                summary = rs.seed_sandbox(Path(td), port=port, preset=preset)
                self.assertEqual(summary["preset"], preset)
                self.assertTrue((Path(td) / "state" / "hub.db").is_file())


class RouteAndUtilityTests(unittest.TestCase):
    def test_web_hash_routes_never_embed_token(self) -> None:
        u1 = rs.build_route_url(
            "web",
            "http://127.0.0.1:41234",
            "bot/assistant?panel=detail&token=LEAK",
            theme="dark",
            lang="zh-CN",
        )
        self.assertEqual(
            u1,
            "http://127.0.0.1:41234/#/bot/assistant?panel=detail&theme=dark&lang=zh-CN",
        )
        self.assertNotIn("LEAK", u1)
        self.assertNotIn("token=", u1)

        u2 = rs.build_route_url(
            "web",
            "http://127.0.0.1:41234/",
            "#/settings/context",
            theme="light",
            lang="en",
        )
        self.assertEqual(
            u2,
            "http://127.0.0.1:41234/#/settings/context?theme=light&lang=en",
        )
        self.assertEqual(
            rs.build_web_hash("create-bot", theme="dark", lang="zh-CN"),
            "#/create-bot?theme=dark&lang=zh-CN",
        )

    def test_native_deeplink_routes_and_connect(self) -> None:
        self.assertEqual(
            rs.build_route_url(
                "macos",
                "http://127.0.0.1:41234",
                "bot/assistant?panel=files",
                theme="dark",
                lang="zh-CN",
            ),
            "pebble://bot/assistant?panel=files&theme=dark&lang=zh-CN",
        )
        self.assertEqual(
            rs.build_route_url(
                "ios",
                "http://127.0.0.1:41234",
                "settings/models",
                theme="light",
                lang="en",
            ),
            "pebble://settings/models?theme=light&lang=en",
        )
        self.assertEqual(
            rs.build_route_url(
                "android",
                "http://127.0.0.1:41234",
                "desktop?target=local&bot=assistant",
                theme="dark",
                lang="zh-CN",
            ),
            "pebble://desktop?target=local&bot=assistant&theme=dark&lang=zh-CN",
        )
        self.assertEqual(
            rs.build_route_url(
                "ipad",
                "http://127.0.0.1:41234",
                "close-settings",
                theme="light",
                lang="zh-CN",
            ),
            "pebble://close-settings?theme=light&lang=zh-CN",
        )
        self.assertEqual(
            rs.build_connect_url("http://127.0.0.1:41234", "tok_abc"),
            "pebble://connect?link=http%3A%2F%2F127.0.0.1%3A41234&token=tok_abc",
        )

    def test_detect_simulator_and_window_ids_and_png_validation(self) -> None:
        sim_payload = json.dumps(
            {
                "devices": {
                    "com.apple.CoreSimulator.SimRuntime.iOS-18-4": [
                        {"udid": "IPHONE-UDID-1", "name": "iPhone 16 Pro", "state": "Booted"},
                        {"udid": "IPAD-UDID-2", "name": "iPad Pro 13-inch (M4)", "state": "Booted"},
                    ]
                }
            }
        )
        self.assertEqual(rs.detect_booted_simulator("iphone", sim_payload), "IPHONE-UDID-1")
        self.assertEqual(rs.detect_booted_simulator("ipad", sim_payload), "IPAD-UDID-2")

        win_env = json.dumps(
            {
                "ok": True,
                "data": {
                    "windows": [
                        {"windowId": "w-202"},
                        {"id": "w-101", "app": "Pebble"},
                        {"window_id": "w-202"},
                    ]
                },
            }
        )
        self.assertEqual(rs.parse_agent_desktop_window_ids(win_env), ["w-101", "w-202"])

        with tempfile.TemporaryDirectory() as td:
            good = _write_fake_png(Path(td) / "good.png", size=2048)
            ok, sz, err = rs.validate_png(good)
            self.assertTrue(ok)
            self.assertEqual(sz, 2048)
            self.assertEqual(err, "")

            tiny = _write_fake_png(Path(td) / "tiny.png", size=128)
            ok_tiny, _, err_tiny = rs.validate_png(tiny)
            self.assertFalse(ok_tiny)
            self.assertIn("too small", err_tiny)

            bad_hdr = Path(td) / "bad.png"
            bad_hdr.write_bytes(b"NOT_A_PNG" * 300)
            ok_bad, _, err_bad = rs.validate_png(bad_hdr)
            self.assertFalse(ok_bad)
            self.assertIn("magic", err_bad)


class GalleryGeneratorTests(unittest.TestCase):
    def test_gallery_format_side_by_side_and_no_carousel(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            out = Path(td)
            mac_dark = _write_fake_png(out / "macos_bot_assistant_dark.png")
            ipad_dark = _write_fake_png(out / "ipad_bot_assistant_dark.png")
            web_dark = _write_fake_png(out / "web_wide_bot_assistant_dark.png")

            meta = {
                "url": "http://127.0.0.1:45123",
                "routes": ["bot/assistant", "settings/general"],
                "themes": ["dark", "light"],
                "lang": "zh-CN",
                "generatedAt": "2026-11-30T22:00:00Z",
                "cleanupStatus": "已终止隔离测试服务（端口 45123 已释放）",
                "targets": [
                    {
                        "target": "web",
                        "status": "ok",
                        "reason": "",
                        "captures": [
                            {
                                "route": "bot/assistant",
                                "theme": "dark",
                                "lang": "zh-CN",
                                "viewport": "wide (1440x900)",
                                "path": str(web_dark),
                                "bytes": 2048,
                                "valid": True,
                                "error": "",
                            }
                        ],
                    },
                    {
                        "target": "macos",
                        "status": "ok",
                        "reason": "",
                        "captures": [
                            {
                                "route": "bot/assistant",
                                "theme": "dark",
                                "lang": "zh-CN",
                                "viewport": "macOS window",
                                "path": str(mac_dark),
                                "bytes": 2048,
                                "valid": True,
                                "error": "",
                            }
                        ],
                    },
                    {
                        "target": "ipad",
                        "status": "ok",
                        "reason": "",
                        "captures": [
                            {
                                "route": "bot/assistant",
                                "theme": "dark",
                                "lang": "zh-CN",
                                "viewport": "ipad simulator",
                                "path": str(ipad_dark),
                                "bytes": 2048,
                                "valid": True,
                                "error": "",
                            }
                        ],
                    },
                    {
                        "target": "android",
                        "status": "skipped",
                        "reason": "no online Android device",
                        "captures": [],
                    },
                    {
                        "target": "ios",
                        "status": "partial",
                        "reason": "capture failed",
                        "captures": [
                            {
                                "route": "bot/assistant",
                                "theme": "dark",
                                "lang": "zh-CN",
                                "viewport": "iphone simulator",
                                "path": str(out / "missing.png"),
                                "bytes": 0,
                                "valid": False,
                                "error": "file missing",
                            }
                        ],
                    },
                ],
            }

            md = rs.generate_gallery_markdown(meta)
            # Strictly NO carousel blocks (docs/rules/visual-regression.md §4)
            self.assertNotIn("```carousel", md)
            self.assertNotIn("<!-- slide -->", md)

            # Top metadata header checks
            self.assertIn("端口 `45123`", md)
            self.assertIn("12 / 13 / 14 / 15 / 17 / 20", md)
            self.assertIn("12 / 13 / 15 / 16 / 17 / 20", md)
            self.assertIn("已终止隔离测试服务", md)

            # Side-by-side macOS vs iPadOS adjacent ordering
            self.assertIn("## 跨端并排对比（macOS vs iPadOS）", md)
            mac_img = f"![macOS — bot/assistant（深色）]({mac_dark})"
            ipad_img = f"![iPadOS — bot/assistant（深色）]({ipad_dark})"
            self.assertIn(f"{mac_img}\n{ipad_img}", md)

            # Plain Markdown image embedding for Web
            self.assertIn(f"![Web — bot/assistant（深色 · wide (1440x900)）]({web_dark})", md)

            # Explicit skipped section with Android & iOS reasons
            self.assertIn("## 未覆盖 / 跳过项", md)
            self.assertIn("no online Android device", md)
            self.assertIn("iOS", md)


def _parse_go_version_tuple(raw: str) -> tuple[int, int, int] | None:
    m = re.search(r"(\d+)\.(\d+)(?:\.(\d+))?", raw)
    if not m:
        return None
    return int(m.group(1)), int(m.group(2)), int(m.group(3) or 0)


def _go_mod_required_version(repo_root: Path) -> tuple[int, int, int] | None:
    go_mod = repo_root / "go.mod"
    if not go_mod.is_file():
        return None
    for line in go_mod.read_text(encoding="utf-8").splitlines():
        m = re.match(r"^\s*go\s+(\d+\.\d+(?:\.\d+)?)\s*$", line)
        if m:
            return _parse_go_version_tuple(m.group(1))
    return None


def _installed_go_version(go_bin: str) -> tuple[int, int, int] | None:
    env = dict(os.environ)
    env["GOTOOLCHAIN"] = "local"
    proc = subprocess.run(
        [go_bin, "version"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    if proc.returncode != 0:
        return None
    m = re.search(r"\bgo(\d+\.\d+(?:\.\d+)?)\b", proc.stdout)
    return _parse_go_version_tuple(m.group(1)) if m else None


class SandboxEndToEndTests(unittest.TestCase):
    _temp_bin_dir: tempfile.TemporaryDirectory[str] | None = None
    _pebble_bin: str = ""

    @classmethod
    def setUpClass(cls) -> None:
        existing = REPO_ROOT / "bin" / "pebble"
        if existing.is_file() and os.access(existing, os.X_OK):
            cls._pebble_bin = str(existing)
            return

        go_bin = shutil.which("go")
        if not go_bin:
            raise unittest.SkipTest("go toolchain and bin/pebble unavailable")

        req_ver = _go_mod_required_version(REPO_ROOT)
        got_ver = _installed_go_version(go_bin)
        if req_ver is not None and (got_ver is None or got_ver < req_ver):
            raise unittest.SkipTest(
                f"bin/pebble not built and installed Go {got_ver} < go.mod requirement {req_ver}"
            )

        cls._temp_bin_dir = tempfile.TemporaryDirectory(prefix="pebble-test-bin-")
        built = Path(cls._temp_bin_dir.name) / "pebble"
        tags_file = SCRIPTS_DIR / "go-build-tags.txt"
        cmd = [go_bin, "build"]
        if tags_file.is_file():
            tags = [
                ln.strip()
                for ln in tags_file.read_text(encoding="utf-8").splitlines()
                if ln.strip() and not ln.strip().startswith("#")
            ]
            if tags:
                cmd.append(f"-tags={','.join(tags)}")
        cmd.extend(["-o", str(built), "./cmd/pebble"])
        env = dict(os.environ)
        env["GOTOOLCHAIN"] = "local"
        subprocess.run(cmd, cwd=REPO_ROOT, env=env, check=True, capture_output=True, text=True)
        cls._pebble_bin = str(built)

    @classmethod
    def tearDownClass(cls) -> None:
        if cls._temp_bin_dir is not None:
            cls._temp_bin_dir.cleanup()

    def _http_json(
        self,
        url: str,
        *,
        token: str = "",
        method: str = "GET",
        body: dict | None = None,
    ) -> tuple[int, dict, dict[str, str]]:
        headers: dict[str, str] = {}
        data = None
        if token:
            headers["Authorization"] = f"Bearer {token}"
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                raw = resp.read().decode("utf-8")
                return resp.status, json.loads(raw), dict(resp.headers.items())
        except urllib.error.HTTPError as e:
            raw = e.read().decode("utf-8")
            return e.code, json.loads(raw) if raw else {}, dict(e.headers.items())

    def test_sandbox_refuses_port_3789(self) -> None:
        proc = subprocess.run(
            [
                str(SCRIPTS_DIR / "regression-sandbox.sh"),
                "start",
                "--port=3789",
                f"--bin={self._pebble_bin}",
            ],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("3789", proc.stderr)

    def test_sandbox_start_query_and_stop_lifecycle(self) -> None:
        sandbox_sh = str(SCRIPTS_DIR / "regression-sandbox.sh")
        start_proc = subprocess.run(
            [
                sandbox_sh,
                "start",
                "--preset=full",
                f"--bin={self._pebble_bin}",
                "--json",
            ],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        )
        meta = json.loads(start_proc.stdout)
        url = meta["url"]
        port = int(meta["port"])
        token = meta["token"]
        sdir = Path(meta["dir"])
        pid = int(meta["pid"])

        try:
            self.assertNotEqual(port, 3789)
            self.assertTrue(url.startswith("http://127.0.0.1:"))
            self.assertTrue(token.startswith("regress_"))
            self.assertTrue((sdir / "sandbox.pid").is_file())
            self.assertTrue((sdir / "sandbox.json").is_file())
            self.assertEqual((sdir / "sandbox.json").stat().st_mode & 0o777, 0o600)

            # /healthz works without auth
            st_h, body_h, _ = self._http_json(f"{url}/healthz")
            self.assertEqual(st_h, 200)
            self.assertTrue(body_h.get("ok"))

            # /api/bots requires auth token
            st_unauth, _, _ = self._http_json(f"{url}/api/bots")
            self.assertEqual(st_unauth, 401)

            # POST /api/login sets HttpOnly cookie
            st_login, body_login, login_hdrs = self._http_json(
                f"{url}/api/login", method="POST", body={"token": token}
            )
            self.assertEqual(st_login, 200)
            self.assertTrue(body_login.get("ok"))
            set_cookie = login_hdrs.get("Set-Cookie") or login_hdrs.get("set-cookie") or ""
            self.assertIn("bot_hub_token=", set_cookie)

            # Authenticated /api/bots returns both seeded bots
            st_bots, body_bots, _ = self._http_json(f"{url}/api/bots", token=token)
            self.assertEqual(st_bots, 200)
            bot_ids = [b["id"] for b in body_bots.get("bots", [])]
            self.assertEqual(bot_ids, ["assistant", "coder"])

            # /api/bots/assistant/messages returns seeded rich turns
            st_msgs, body_msgs, _ = self._http_json(
                f"{url}/api/bots/assistant/messages", token=token
            )
            self.assertEqual(st_msgs, 200)
            msgs = body_msgs.get("messages", [])
            self.assertGreaterEqual(len(msgs), 7)
            roles = {m.get("role") for m in msgs}
            self.assertTrue(
                {"user", "assistant", "agent_reply", "context_rotation", "system", "stage"}.issubset(
                    roles
                )
            )

            # /api/settings returns onboardingCompleted & showContextStats
            st_set, body_set, _ = self._http_json(f"{url}/api/settings", token=token)
            self.assertEqual(st_set, 200)
            self.assertTrue(body_set["onboarding"]["completed"])
            self.assertTrue(body_set["showContextStats"])

            # /api/context-stats & /api/memory/status & /api/bots/assistant/files
            st_ctx, body_ctx, _ = self._http_json(f"{url}/api/context-stats", token=token)
            self.assertEqual(st_ctx, 200)
            self.assertGreaterEqual(body_ctx.get("rotationCount", 0), 2)
            self.assertGreaterEqual(body_ctx.get("cacheEvalCount", 0), 6)

            st_mem, body_mem, _ = self._http_json(f"{url}/api/memory/status", token=token)
            self.assertEqual(st_mem, 200)
            self.assertGreaterEqual(body_mem.get("docCount", 0), 5)

            st_files, body_files, _ = self._http_json(
                f"{url}/api/bots/assistant/files", token=token
            )
            self.assertEqual(st_files, 200)
            names = {e.get("name") for e in body_files.get("entries", [])}
            self.assertTrue({"README.md", "sample.go", "notes.txt"}.issubset(names))
        finally:
            stop_proc = subprocess.run(
                [sandbox_sh, "stop", str(sdir)],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(stop_proc.returncode, 0, msg=stop_proc.stderr)

        # Assert PID exited, port released, and sandbox directory deleted
        with self.assertRaises(ProcessLookupError):
            os.kill(pid, 0)
        self.assertTrue(rs.wait_port_free(port, timeout=2.0))
        self.assertFalse(sdir.exists())

    def test_ui_regress_orchestrator_skips_missing_target_and_refuses_3789(self) -> None:
        ui_sh = str(SCRIPTS_DIR / "ui-regress.sh")
        with tempfile.TemporaryDirectory() as td:
            out_dir = Path(td) / "shots"
            # Must refuse port 3789
            bad = subprocess.run(
                [ui_sh, "--url", "http://127.0.0.1:3789", "--out", str(out_dir), "--targets", "macos"],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(bad.returncode, 0)
            self.assertIn("3789", bad.stderr)

            # Missing macOS bundle + Wails bundle -> completes gracefully with skipped gallery report
            gallery = Path(td) / "gallery.md"
            ok = subprocess.run(
                [
                    ui_sh,
                    "--url",
                    "http://127.0.0.1:45999",
                    "--out",
                    str(out_dir),
                    "--targets",
                    "macos, wails",
                    "--routes",
                    "bot/assistant, settings/general",
                    "--themes",
                    "dark, light",
                    "--macos-app",
                    str(Path(td) / "nonexistent.app"),
                    "--wails-app",
                    str(Path(td) / "nonexistent-wails.app"),
                    "--gallery",
                    str(gallery),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(ok.returncode, 0, msg=ok.stderr)
            self.assertTrue(gallery.is_file())
            md = gallery.read_text(encoding="utf-8")
            self.assertNotIn("```carousel", md)
            self.assertIn("端口 `45999`", md)
            self.assertIn("## 未覆盖 / 跳过项", md)
            self.assertIn("macOS", md)
            self.assertIn("Wails Desktop", md)

            # End-to-end --auto-sandbox lifecycle: starts sandbox, generates gallery, and cleans up
            auto_gallery = Path(td) / "auto_gallery.md"
            auto_out = Path(td) / "auto_shots"
            auto_proc = subprocess.run(
                [
                    ui_sh,
                    "--auto-sandbox",
                    f"--bin={self._pebble_bin}",
                    "--preset=chat",
                    "--out",
                    str(auto_out),
                    "--targets",
                    "macos",
                    "--macos-app",
                    str(Path(td) / "nonexistent.app"),
                    "--gallery",
                    str(auto_gallery),
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(auto_proc.returncode, 0, msg=auto_proc.stderr)
            self.assertTrue(auto_gallery.is_file())
            auto_md = auto_gallery.read_text(encoding="utf-8")
            self.assertIn("已自动终止隔离测试服务", auto_md)
            self.assertNotIn("端口 `3789`", auto_md)
            self.assertNotIn("```carousel", auto_md)

    def test_sandbox_shell_export_mode(self) -> None:
        sandbox_sh = str(SCRIPTS_DIR / "regression-sandbox.sh")
        proc = subprocess.run(
            [
                sandbox_sh,
                "start",
                "--preset=chat",
                "--no-token",
                f"--bin={self._pebble_bin}",
            ],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        )
        exports: dict[str, str] = {}
        for line in proc.stdout.splitlines():
            if line.startswith("export ") and "=" in line:
                k, v = line[len("export ") :].split("=", 1)
                exports[k] = v.strip("'\"")
        self.assertIn("PEBBLE_SANDBOX_URL", exports)
        self.assertIn("PEBBLE_SANDBOX_DIR", exports)
        self.assertIn("PEBBLE_SANDBOX_PID", exports)
        self.assertEqual(exports.get("PEBBLE_SANDBOX_TOKEN", ""), "")

        sdir = Path(exports["PEBBLE_SANDBOX_DIR"])
        pid = int(exports["PEBBLE_SANDBOX_PID"])
        try:
            st, body, _ = self._http_json(f"{exports['PEBBLE_SANDBOX_URL']}/api/bots")
            self.assertEqual(st, 200)
            self.assertEqual([b["id"] for b in body.get("bots", [])], ["assistant", "coder"])
        finally:
            subprocess.run([sandbox_sh, "stop", str(sdir)], cwd=REPO_ROOT, check=True)
        with self.assertRaises(ProcessLookupError):
            os.kill(pid, 0)
        self.assertFalse(sdir.exists())


class ScriptHardeningTests(unittest.TestCase):
    def test_sandbox_stop_refuses_to_kill_unrelated_pid(self) -> None:
        sandbox_sh = str(SCRIPTS_DIR / "regression-sandbox.sh")
        unrelated = subprocess.Popen(
            [sys.executable, "-c", "import time; time.sleep(30)"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        try:
            with tempfile.TemporaryDirectory(prefix="pebble-unrelated-pid-") as td:
                sdir = Path(td) / "sb"
                sdir.mkdir(mode=0o700)
                (sdir / "sandbox.pid").write_text(f"{unrelated.pid}\n", encoding="utf-8")
                (sdir / "sandbox.json").write_text(
                    json.dumps({"pid": unrelated.pid, "dir": str(sdir), "port": 0}) + "\n",
                    encoding="utf-8",
                )
                os.chmod(sdir / "sandbox.json", 0o600)

                proc = subprocess.run(
                    [sandbox_sh, "stop", str(sdir)],
                    cwd=REPO_ROOT,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc.returncode, 0, msg=proc.stderr)
                self.assertIn("refusing to kill pid", proc.stderr)
                self.assertFalse(sdir.exists())
                # Unrelated process must still be alive.
                self.assertIsNone(unrelated.poll())
                os.kill(unrelated.pid, 0)
        finally:
            unrelated.terminate()
            try:
                unrelated.wait(timeout=5)
            except subprocess.TimeoutExpired:
                unrelated.kill()
                unrelated.wait(timeout=5)

    def test_ui_regress_android_shell_quoting_prevents_injection(self) -> None:
        ui_sh = str(SCRIPTS_DIR / "ui-regress.sh")
        with tempfile.TemporaryDirectory(prefix="pebble-adb-quote-") as td:
            root = Path(td)
            fake_bin = root / "bin"
            fake_bin.mkdir()
            marker = root / "pwned"
            log_file = root / "adb_cmds.log"
            fake_adb = fake_bin / "adb"
            fake_adb.write_text(
                f"""#!/usr/bin/env bash
set -euo pipefail
if [ "$1" = "devices" ]; then
  printf 'List of devices attached\\nemulator-5554\\tdevice\\n'
  exit 0
fi
if [ "$1" = "-s" ]; then
  shift 2
fi
case "$1" in
  shell)
    shift
    if [ "$*" = "pm list packages ai.pebble.android" ]; then
      echo "package:ai.pebble.android"
      exit 0
    fi
    printf '%s\\n' "$*" >> {json.dumps(str(log_file))}
    # Execute under POSIX sh with a dummy `am` function so any shell injection would run.
    sh -c 'am() {{ :; }}; '"$*"
    ;;
  reverse)
    exit 0
    ;;
  exec-out)
    python3 -c 'import sys; sys.stdout.buffer.write(b"\\x89PNG\\r\\n\\x1a\\n" + b"\\x00" * 2040)'
    ;;
esac
""",
                encoding="utf-8",
            )
            os.chmod(fake_adb, 0o755)

            out_dir = root / "shots"
            hostile_token = f"tok'$(touch {marker})';touch {marker};'end"
            env = dict(os.environ)
            env["PATH"] = f"{fake_bin}:{env.get('PATH', '')}"

            proc = subprocess.run(
                [
                    ui_sh,
                    "--url",
                    "http://127.0.0.1:45997",
                    "--token",
                    hostile_token,
                    "--out",
                    str(out_dir),
                    "--targets",
                    "android",
                    "--routes",
                    "bot/assistant",
                    "--themes",
                    "dark",
                    "--settle-ms",
                    "50",
                ],
                cwd=REPO_ROOT,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, msg=proc.stderr)
            self.assertFalse(marker.exists(), "shell injection executed via adb shell")
            cmds = log_file.read_text(encoding="utf-8").splitlines()
            self.assertGreaterEqual(len(cmds), 2)
            self.assertTrue(any("pebble://connect" in c for c in cmds))
            self.assertTrue(any("pebble://bot/assistant" in c for c in cmds))

    def test_build_tunnel_scripts_portable_hash_go_version_and_non_nesting_cache(self) -> None:
        android_script = (SCRIPTS_DIR / "build-tunnel-android.sh").read_text(encoding="utf-8")
        ios_script = (SCRIPTS_DIR / "build-tunnel-ios.sh").read_text(encoding="utf-8")

        for name, text in (("build-tunnel-android.sh", android_script), ("build-tunnel-ios.sh", ios_script)):
            self.assertIn("sha256sum", text, f"{name} missing sha256sum fallback")
            self.assertIn("go version", text, f"{name} missing go version in cache hash")
            self.assertIn("-print0", text, f"{name} must use find -print0")
            self.assertIn("sort -z", text, f"{name} must use sort -z")
            self.assertIn("xargs -0", text, f"{name} must use xargs -0")

        # Exercise space-in-ROOT, sha256sum-only Linux PATH, go-version sensitivity, and
        # concurrent cache publish non-nesting directly using extracted script functions.
        with tempfile.TemporaryDirectory(prefix="pebble tunnel spaces ") as td:
            root = Path(td) / "repo with spaces"
            (root / "cmd" / "libbothub").mkdir(parents=True)
            (root / "internal" / "tunnel").mkdir(parents=True)
            (root / "scripts").mkdir(parents=True)
            (root / "cmd" / "libbothub" / "main.go").write_text("package main\n", encoding="utf-8")
            (root / "internal" / "tunnel" / "t.go").write_text("package tunnel\n", encoding="utf-8")
            (root / "go.mod").write_text("module test\n", encoding="utf-8")
            (root / "go.sum").write_text("", encoding="utf-8")
            (root / "scripts" / "build-tunnel-android.sh").write_text(android_script, encoding="utf-8")
            (root / "scripts" / "go-build-tags.txt").write_text("ts_omit_aws\n", encoding="utf-8")

            # Fake bin exposing sha256sum (wrapping python hashlib) and go, deliberately WITHOUT shasum.
            fake_bin = Path(td) / "linuxbin"
            fake_bin.mkdir()
            for tool in ("find", "sort", "xargs", "awk", "mktemp", "mkdir", "rmdir", "mv", "rm", "bash"):
                src = shutil.which(tool)
                if src:
                    os.symlink(src, fake_bin / tool)
            sha256sum = fake_bin / "sha256sum"
            sha256sum.write_text(
                f"""#!{sys.executable}
import hashlib, sys
paths = sys.argv[1:]
if not paths:
    print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest() + "  -")
else:
    for p in paths:
        with open(p, "rb") as f:
            print(hashlib.sha256(f.read()).hexdigest() + "  " + p)
""",
                encoding="utf-8",
            )
            os.chmod(sha256sum, 0o755)
            fake_go = fake_bin / "go"
            fake_go.write_text(
                '#!/usr/bin/env bash\necho "go version ${FAKE_GO_VER:-go1.25.0} linux/amd64"\n',
                encoding="utf-8",
            )
            os.chmod(fake_go, 0o755)

            harness = """
set -euo pipefail
ROOT="$1"
TAGS_FILE="$ROOT/scripts/go-build-tags.txt"
PREBUILT="/fake/ndk"
GO_TAGS="ts_omit_aws"
ABIS_NORM="arm64-v8a"
CACHE_ROOT="$2"
CACHE_DIR="$CACHE_ROOT/hash1"
TMP_CACHE=""
LOCK_DIR=""
# Extract SHA256_CMD + GO_VERSION + compute_hash + cleanup + publish_cache from script.
eval "$(awk '/^if command -v shasum/,/^}/' "$ROOT/scripts/build-tunnel-android.sh")"
eval "$(awk '/^cleanup\\(\\)/,/^trap cleanup EXIT/' "$ROOT/scripts/build-tunnel-android.sh")"
eval "$(awk '/^publish_cache\\(\\)/,/^}/' "$ROOT/scripts/build-tunnel-android.sh")"
if [ "$3" = "hash" ]; then
  compute_hash
else
  mkdir -p "$CACHE_ROOT"
  TMP_CACHE="$(mktemp -d "$CACHE_ROOT/.tmp.XXXXXX")"
  mkdir -p "$TMP_CACHE/arm64-v8a"
  echo "payload-$4" > "$TMP_CACHE/arm64-v8a/libbothub.so"
  publish_cache "$TMP_CACHE" "$CACHE_DIR" 0
fi
"""
            env1 = {"PATH": str(fake_bin), "FAKE_GO_VER": "go1.25.0"}
            env2 = {"PATH": str(fake_bin), "FAKE_GO_VER": "go1.26.0"}
            cache_root = Path(td) / "cache"
            h1 = subprocess.run(
                ["bash", "-c", harness, "--", str(root), str(cache_root), "hash"],
                env=env1,
                capture_output=True,
                text=True,
                check=True,
            ).stdout.strip()
            h2 = subprocess.run(
                ["bash", "-c", harness, "--", str(root), str(cache_root), "hash"],
                env=env2,
                capture_output=True,
                text=True,
                check=True,
            ).stdout.strip()
            self.assertEqual(len(h1), 64)
            self.assertNotEqual(h1, h2, "changing go version must change cache hash")

            # Simulate concurrent cache-miss publishes and verify zero nested .tmp.* inside CACHE_DIR.
            procs = [
                subprocess.Popen(
                    ["bash", "-c", harness, "--", str(root), str(cache_root), "publish", str(i)],
                    env=env1,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    text=True,
                )
                for i in range(6)
            ]
            for p in procs:
                _, err = p.communicate(timeout=15)
                self.assertEqual(p.returncode, 0, msg=err)

            cache_dir = cache_root / "hash1"
            self.assertTrue((cache_dir / "arm64-v8a" / "libbothub.so").is_file())
            entries = [p.name for p in cache_dir.iterdir()]
            self.assertEqual(entries, ["arm64-v8a"], f"unexpected nested entries in cache dir: {entries}")
            leftover = [p.name for p in cache_root.iterdir() if p.name != "hash1"]
            self.assertEqual(leftover, [], f"leftover temp/lock entries in cache root: {leftover}")


if __name__ == "__main__":
    unittest.main()
