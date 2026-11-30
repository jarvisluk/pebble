#!/usr/bin/env python3
"""Unit tests for scripts/e2e/remote_regression.py."""

from __future__ import annotations

import tempfile
import unittest
from pathlib import Path

from scripts.e2e import remote_regression as rr


class RemoteRegressionTests(unittest.TestCase):
    def test_split_and_build_pairing_link(self) -> None:
        clean, tok = rr.split_link_and_token("tailcat://connect/tc123?port=3789#token=abc%2B123")
        self.assertEqual(clean, "tailcat://connect/tc123?port=3789")
        self.assertEqual(tok, "abc+123")
        rebuilt = rr.build_pairing_link(clean, tok)
        self.assertEqual(rebuilt, "tailcat://connect/tc123?port=3789#token=abc%2B123")

    def test_build_deep_link_combines_link_and_bot(self) -> None:
        url = rr.build_deep_link("tailcat://connect/tc123?port=3789#token=s3cr3t", "e2e-reg-01")
        self.assertTrue(url.startswith("pebble://connect?"))
        self.assertIn("bot=e2e-reg-01", url)
        self.assertIn("link=tailcat%3A%2F%2Fconnect%2Ftc123", url)

    def test_redact_secrets_masks_tokens(self) -> None:
        raw = (
            "pebble://connect?link=tailcat%3A%2F%2Fconnect%2Ftc1%23token%3Dsupersecret123&bot=b1 "
            "Authorization: Bearer supersecret123 tailcat://connect/tc1#token=supersecret123"
        )
        redacted = rr.redact_secrets(raw, ["supersecret123"])
        self.assertNotIn("supersecret123", redacted)

    def test_safe_temp_bot_id_guard(self) -> None:
        self.assertTrue(rr.is_safe_temp_bot_id("e2e-reg-1130220000-ab12"))
        self.assertFalse(rr.is_safe_temp_bot_id("assistant"))
        self.assertFalse(rr.is_safe_temp_bot_id("e2e-reg-../other"))

    def test_make_smoke_task_is_deterministic(self) -> None:
        prompt, expected = rr.make_smoke_task("run42")
        self.assertNotIn(expected, prompt)  # Must not leak computed answer in prompt
        self.assertIn("PEBBLE_E2E_OK:run42:PRODUCT", prompt)
        self.assertTrue(expected.startswith("PEBBLE_E2E_OK:run42:"))
        self.assertIn("send_message", prompt)

    def test_make_screen_task_is_deterministic_and_short(self) -> None:
        prompt, expected = rr.make_screen_task("run88")
        self.assertNotIn(expected, prompt)
        self.assertLess(len(prompt), 80)
        self.assertIn("RUN_E2E_SCREEN", prompt)
        self.assertIn("Calculator", rr.SCREEN_BOT_INSTRUCTIONS)
        self.assertIn("calc_proof_<TAG>.png", rr.SCREEN_BOT_INSTRUCTIONS)
        self.assertTrue(expected.startswith("PEBBLE_E2E_OK:run88:"))

    def test_make_desktop_task_is_deterministic_and_uses_screen(self) -> None:
        prompt, expected = rr.make_desktop_task("run99")
        self.assertNotIn(expected, prompt)
        self.assertLess(len(prompt), 80)
        self.assertIn("RUN_E2E_DESKTOP", prompt)
        self.assertIn("Calculator", rr.DESKTOP_BOT_INSTRUCTIONS)
        self.assertIn("calc_proof_<TAG>.png", rr.DESKTOP_BOT_INSTRUCTIONS)
        self.assertIn("agent-desktop", rr.DESKTOP_BOT_INSTRUCTIONS)
        self.assertIn("send_message", rr.DESKTOP_BOT_INSTRUCTIONS)
        self.assertTrue(expected.startswith("PEBBLE_E2E_OK:run99:"))

    def test_require_tools_rejects_empty_tools(self) -> None:
        with self.assertRaises(rr.RegressionError):
            rr.verify_bot_binding_and_reply(
                bot={"harness": "opencode", "model": "m1"},
                reply={"tools": []},
                role="assistant",
                expected_harness="opencode",
                expected_model="m1",
                require_tools=True,
            )

    def test_agent_desktop_node_helpers(self) -> None:
        node = {
            "ref_id": "@s123:e9",
            "role": "button",
            "native_id": {"kind": "ax_identifier", "value": "chat.composer.send"},
        }
        refs: list[dict] = []
        rr.extract_refs_from_agent_desktop({"tree": [node]}, refs)
        self.assertEqual(len(refs), 1)
        self.assertEqual(rr.node_ref(refs[0]), "@s123:e9")
        self.assertEqual(rr.node_identifier(refs[0]), "chat.composer.send")

    def test_load_env_file(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            p = Path(td) / "e2e.env"
            p.write_text('# comment\nPEBBLE_E2E_HARNESS="codex"\nPEBBLE_E2E_MODEL=gpt-5.4\n', encoding="utf-8")
            got = rr.load_env_file(p)
            self.assertEqual(got["PEBBLE_E2E_HARNESS"], "codex")
            self.assertEqual(got["PEBBLE_E2E_MODEL"], "gpt-5.4")

    def test_parse_android_bounds(self) -> None:
        self.assertEqual(rr._parse_android_bounds("[100,200][300,400]"), (200, 300))
        self.assertIsNone(rr._parse_android_bounds("bad"))

    def test_verify_bot_binding_checks_harness_and_model(self) -> None:
        res = rr.verify_bot_binding_and_reply(
            bot={"harness": "opencode", "model": "m1", "session": {"sessionId": "s1", "turnCount": 1}},
            reply={"durationMs": 1234, "costUsd": 0.001, "tools": ["send_message"]},
            role="assistant",
            expected_harness="opencode",
            expected_model="m1",
        )
        self.assertEqual(res["durationMs"], 1234)
        with self.assertRaises(rr.RegressionError):
            rr.verify_bot_binding_and_reply(
                bot={"harness": "codex", "model": "m1"},
                reply={},
                role="assistant",
                expected_harness="opencode",
                expected_model="m1",
            )


if __name__ == "__main__":
    unittest.main()
