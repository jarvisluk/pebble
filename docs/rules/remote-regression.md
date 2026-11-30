# 真实远端模型回归手册（按需触发）

> **触发定位**：本流程为**按需执行（Opt-in）**的真实端到端回归，**不纳入**日常 `make test` 或轻量提交门禁。适合在以下时机执行：
> - 本机或远端主机（如 Mac mini）完成 App / 服务端更新后；
> - 改动涉及隧道（Tailcat / Tailscale）、远端连接/鉴权、Deep Link、SSE 实时流、聊天输入框、模型选择或 Harness 调度链路时；
> - 发版前冒烟验证。

## 1. 工作流概览

编排入口为 [`scripts/e2e/remote_regression.py`](../../scripts/e2e/remote_regression.py)（纯 Python 标准库，零额外依赖），执行顺序：

1. **按需更新本机与远端**：
   - `--build`：重新构建受影响端（Web / macOS / Android）；
   - `--update-remote --remote-ssh <host>`：将本机已正式签名的 `bin/Pebble.app` 原子同步至远端 `/Applications/Pebble.app`（**保留原签名与 TCC 权限，不在无证书的远端重新 ad-hoc 签名**）并平滑重启，等待 `/healthz` 与 Tailcat 就绪。
2. **远端前置校验（Fail-Fast）**：核对远端版本、协议号、目标 `harness` 已安装且目标 `model` 可用。
3. **临时隔离 Bot**：通过 `POST /api/bots?validate=1` 在远端创建带 `e2e-reg-` 前缀、`privateSessions=true`、`permissionMode=auto` 的临时 Bot，绝不触碰生产 Bot。
4. **真实客户端直连并执行任务**：
   - **macOS**：以临时 `PEBBLE_DATA_DIR` + `PEBBLE_E2E_SKIP_UNBOX=1` + `PEBBLE_E2E_BOT_ID` 隔离拉起新包，**不覆盖本机日常 `~/Library/Application Support/pebble/desktop.json`**，通过 `agent-desktop` 驱动真实输入框发送任务；
   - **iOS / iPadOS**：通过组合 Deep Link `pebble://connect?link=<encoded>&bot=<id>` 直连远端并自动进入临时 Bot，使用 `agent-device` 驱动发送；
   - **Android**：`adb install -r` 安装最新 Release APK，通过 `ACTION_VIEW` 打开组合 Deep Link，用 `uiautomator` + `testTag` 定位并驱动发送；
   - **Web**：经 `pebble connect` 真实 Tailcat 代理打开 `/?bot=<id>`，`/api/login` 登录，使用 `agent-browser` 驱动发送。
5. **双源校验与自动清理**：
   - 同时断言远端 `/api/bots/{id}/messages`（`role=assistant` 含唯一确定性口令、无错误消息、`harness`/`model` 匹配、耗时 > 0）与客户端实时 UI 渲染并留存截图；
   - `finally` 阶段强制删除 `e2e-reg-*` 临时 Bot、回收临时数据目录与隧道代理，输出脱敏后的 `report.json` 与 `report.md`（含分阶段耗时表）。

## 2. 快速用法

可选将常用参数保存在本机未入库文件 `~/.config/pebble/e2e.env`：

```bash
PEBBLE_E2E_REMOTE_SSH="mac-mini"
PEBBLE_E2E_HARNESS="opencode"
PEBBLE_E2E_MODEL="opencode/hy4-flash-free"
```

### 常用命令

```bash
# 快速冒烟（仅 macOS + Web，不重编，约几十秒）
make e2e-remote E2E_ARGS="--remote-ssh mac-mini --platforms macos,web --harness opencode --model opencode/hy4-flash-free"

# 更新远端 Mac mini 后，对已构建的 macOS + Web 做真实回归
make e2e-remote E2E_ARGS="--update-remote --remote-ssh mac-mini --platforms macos,web --harness opencode --model opencode/hy4-flash-free"

# 同时测试 App 内 ChatSettingsSheet 切换模型 UI
python3 scripts/e2e/remote_regression.py \
  --remote-ssh mac-mini \
  --platforms macos \
  --harness opencode \
  --model opencode/hy4-flash-free \
  --ui-switch-model

# 进阶工具调用链路（在临时 Bot 工作区写入探针文件并让模型读取回传）
python3 scripts/e2e/remote_regression.py \
  --remote-ssh mac-mini \
  --platforms macos,web \
  --harness opencode \
  --model opencode/hy4-flash-free \
  --task tool
```

## 3. 安全与防污染边界

- 所有 `#token=...` 与 `Bearer ...` 在日志、`report.json`、`report.md` 中自动脱敏为 `***`，绝不写入仓库目录；
- 删除 Bot 前严格校验 `e2e-reg-` 前缀白名单；
- 报告与截图默认输出到系统临时目录或调用方指定的 Artifact 目录，严禁写入 Git 工作区。
