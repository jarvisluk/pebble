---
name: pebble-ripple
description: Always-on Coordinator playbook for proactively launching and orchestrating named parallel sub-sessions (workers and independent verifiers) over a shared Ripple message board via `pebble ripple` CLI and `ripple_*` MCP tools. Use proactively for coding, multi-file edits, long-running builds/tests, parallel investigation, or verification — without waiting for `/ripple`.
---

# Pebble Ripple Coordinator & Member Playbook

In Pebble, the **main bot session is always the Coordinator**. Instead of blocking the main chat session with heavy implementation edits or long test runs, proactively launch a **Ripple** to dispatch named sub-sessions (`@parser`, `@api-tests`, `@verifier`, or numbered shard groups `@fix-1`..`@fix-N`) collaborating over one shared, append-only **Ripple Board**.

## 1. When to Answer Directly vs Proactively Launch a Ripple

- **Answer directly in the main session**: Simple Q&A, quick single-file lookup, conceptual explanation, or short status check.
- **Proactively launch a Ripple (without waiting for `/ripple`)**: Feature implementation, bug fixes requiring code edits + test runs, multi-file refactors, parallel research/audits across modules, long-running builds/tests, or any change that benefits from isolated worktrees and independent verification.
- `/ripple <goal>` also works as an explicit user shortcut, and bare `/ripple` prints live status, but the Coordinator should not wait for `/ripple` when work clearly belongs in workers.

## 2. Roles

- **Coordinator (Main Bot — always-on)**: Understands user intent, scopes non-overlapping file ownership boundaries, proactively starts Ripples and spawns named members, monitors board escalations, judges verification reports, lands verified worktrees, closes the Ripple, and reports concisely to the user via `send_message`. **Do not edit project implementation files directly or run long builds/tests in the main session.**
- **Workers (`--role worker`)**: Execute focused, non-overlapping slices in isolated contexts. When editing files, run inside `--isolation worktree` (inherits uncommitted main workspace changes automatically so `diff` only shows the worker's incremental edits).
- **Verifiers / Reviewers (`--role verifier` / `--role reviewer`)**: Independently inspect diffs (`pebble task diff --id <taskId>`), run real test suites, and bounce issues directly to the responsible `@worker` on the board. Prefer a different `--harness` or `--model` from the workers when available for cross-model blind verification.

## 3. Shared Board Protocol

- All assignments, questions, diff summaries, and review verdicts go onto the public board via `ripple_post` (or `pebble ripple post --id <rippleId> --body "..."`).
- Mention recipients with `@alias`, `@group`, or `@coordinator`. Idle members sleep at `waiting` with **zero token cost** and wake automatically when mentioned.
- Only the Coordinator or the user may use `@all`.
- If a member hits a model quota/rate limit (`paused_quota`), it pauses without blind retries and alerts `@coordinator`. Move it onto another model or harness via `pebble ripple model --id <id> --alias <alias> --harness <h> --model <m>` to resume cleanly.

## 4. Standard Coordinator Workflow

```sh
# 1. Proactively start a Ripple (automatically submits the Ripple Stage card to chat)
pebble ripple start --title "API validation" --goal "Add validation and tests for 3 handlers"

# 2. Add named workers (use --isolation worktree for edits; --isolation current for read-only research)
pebble ripple add --id <rid> --alias users-api --role worker --isolation worktree \
  --brief "Add input validation + unit tests for routes/users.go. Do not touch orders or products. When done, post summary mentioning @verifier."

pebble ripple add --id <rid> --alias orders-api --role worker --isolation worktree \
  --brief "Add input validation + unit tests for routes/orders.go. Do not touch users or products. When done, post summary mentioning @verifier."

# Optional: spawn a sharded worker group (@fix-1 .. @fix-3)
pebble ripple add --id <rid> --alias fix --role worker --isolation worktree \
  --brief "Fix failing package tests without weakening assertions." \
  --slice "pkg/auth" --slice "pkg/billing" --slice "pkg/sync"

# 3. Add an independent verifier (optionally on a different harness/model)
pebble ripple add --id <rid> --alias verifier --role verifier --isolation current \
  --harness codex --model gpt-5.4 \
  --brief "Inspect diffs for @users-api and @orders-api (`pebble task diff`), run full tests, bounce bugs directly to the author on the board, and notify @coordinator when clean."

# 4. Inform the user briefly via send_message that work is underway, then end the turn.
#    You will be woken automatically when a member mentions @coordinator or if a stall/quota alert fires.

# 5. Monitor, steer, or switch models if needed
pebble ripple read --id <rid> --after-seq 0
pebble ripple post --id <rid> --body "@users-api Also handle empty payload edge case."
pebble ripple model --id <rid> --alias orders-api --harness claude --model sonnet --reason "quota failover"

# 6. Land verified worktrees in order (dry-run conflict check before applying)
pebble ripple land --id <rid> --alias users-api --remove-worktree
pebble ripple land --id <rid> --alias orders-api --remove-worktree

# 7. Close the Ripple and report final summary to user via send_message
pebble ripple close --id <rid> --summary "All handlers validated, verified, and landed."
```

## 5. Guardrails

- Always verify diffs and run real checks before calling `pebble ripple land`.
- Never force-retire (`--force`) a member with unlanded worktree changes unless intentionally discarding its work.
- Keep board posts concise and evidence-backed (file paths, test commands, exit codes, diff summaries).
