# agy-acc

[English](README.md) · 简体中文

**Antigravity CLI (`agy`) 多账号隔离工具、免弹窗 macOS 钥匙串助手、实时额度监控，以及原生 [Metrix.Bar](https://metrix.bar/) 菜单栏看板与桌面小组件。**

- **真正的多账号并发** — 在不同终端里同时运行 1 号槽（`agy`）、2 号槽（`agy2`）、3 号槽（`agy3`）……无需反复退出重登或覆盖全局凭据。
- **几乎零额外磁盘占用** — 所有槽位共用同一份 `agy` 二进制程序，skills、规则、MCP 配置、`.gitconfig`、`.ssh`、`.codex` 全部通过软链共享，新建一个槽位仅占约 36 KB。
- **彻底解决重启后钥匙串弹窗** — 隔离槽采用 `~/.agy-N/Library/Keychains/agy-slot.keychain-db` + 相对软链 `login.keychain-db -> agy-slot.keychain-db`，绕开 macOS 对非主目录 `login.keychain-db` 禁止命令行解锁的限制，并在 `agy<N>` 启动前静默预解锁。
- **浏览器授权完自动收尾** — `agy-acc add` / `agy-acc login <槽位>` 会自动监测 OAuth 写入、自动关闭临时拉起的 `agy`、保存槽位并即时推送刷新看板，告别手动连按 `Ctrl+C`。
- **零代理、纯官方直连** — 不拦截不中转任何 CLI 流量；凭据仅保存在本机 macOS 钥匙串与 `0600` 权限的 `~/.gemini/agy-acc/slots.json`，本地 HTTP/WebSocket API 绝不返回任何 token。
- **原生 Metrix.Bar 看板 + 桌面小组件** — 内置 [`dashboards/antigravity.bar`](dashboards/antigravity.bar)，支持多槽位实时 WebSocket 刷新、每账号独立等级徽章（`Ultra`/`Pro`/`Standard`）、刷新节奏刻度线、菜单栏展示模式切换、`Cmd+1..9` 快捷复制启动命令、可选 Rex 终端面板，以及 macOS 小/中/大桌面小组件。

---

## 安装

### 一键安装（macOS，需 Go 1.25+）

```bash
curl -fsSL https://raw.githubusercontent.com/catoncat/agy-acc/main/scripts/install.sh | bash
```

或从本地源码编译安装：

```bash
git clone https://github.com/catoncat/agy-acc.git
cd agy-acc
make service
```

确认 `~/.local/bin` 已在 `PATH` 中：

```bash
export PATH="$HOME/.local/bin:$PATH"
```

---

## 快速上手

```bash
# 1. 导入当前主目录已登录的 agy 账号作为 1 号槽
agy-acc capture

# 2. 新增第 2（或第 3、第 4…）个隔离账号槽位
agy-acc add

# 3. 查看所有槽位的 Gemini 与 Claude/GPT 实时剩余额度
agy-acc status

# 4. 在不同终端里同时运行不同账号
agy     # 1 号槽（主目录 ~）
agy2    # 2 号槽（隔离目录 ~/.agy-2）
agy3    # 3 号槽（隔离目录 ~/.agy-3）
```

---

## CLI 命令一览

| 命令 | 说明 |
| :--- | :--- |
| `agy-acc [status\|usage] [-r] [--json]` | 查看所有槽位与实时模型额度条（`-r` 强制向官方刷新） |
| `agy-acc add [label]` | 在下一个空闲槽位通过浏览器登录新 Google 账号并生成 `agy<N>` |
| `agy-acc login <slot> [label]` | 给指定槽位换号或重新授权（授权完成自动退出并保存） |
| `agy-acc swap <slotA> <slotB>` | 互换两个槽位的编号并同步更新对应钥匙串 |
| `agy-acc use <slot>` | 将 1 号槽（主钥匙串）切换为指定已保存账号 |
| `agy-acc capture [slot] [label]` | 将当前主钥匙串登录态保存到槽位 |
| `agy-acc label <slot> <label>` | 修改槽位别名 |
| `agy-acc remove <slot>` | 从 `slots.json` 移除槽位（保留 `~/.agy-N` 历史对话文件） |
| `agy-acc service <install\|uninstall\|restart\|status\|logs>` | 一键安装/启停 macOS LaunchAgent 后台守护进程（`dev.agy-acc.daemon`） |
| `agy-acc doctor [--fix] [--json]` | 体检并自动修复隔离钥匙串软链、残留 plist、启动脚本与后台服务 |
| `agy-acc daemon [--addr 127.0.0.1:18991]` | 前台运行本机 HTTP + WebSocket 助手服务 |
| `agy-acc version` | 查看版本号与提交哈希 |

---

## 安装 Metrix.Bar 看板与桌面小组件

看板源文件位于 [`dashboards/antigravity.bar`](dashboards/antigravity.bar)（兼容 Metrix.Bar `.bar` v0，支持 `widget="true"`）。

1. 启动本地助手守护进程：
   ```bash
   agy-acc service install
   ```
2. 在 Metrix.Bar 中导入 `dashboards/antigravity.bar`，或打开直装链接：
   ```text
   metrixbar://install?url=https%3A%2F%2Fraw.githubusercontent.com%2Fcatoncat%2Fagy-acc%2Fmain%2Fdashboards%2Fantigravity.bar
   ```
3. （可选）在 macOS 桌面小组件中选择 **Metrix.Bar → Antigravity**，支持小 / 中 / 大三种卡片。

### 看板可配参数（支持中/英/日界面）

- **助手服务地址（`helperUrl`）**：默认 `http://127.0.0.1:18991`。
- **额度提醒（`quotaAlerts`）**：默认关闭。槽位最低可用额度降至 10% 或以下、恢复到 10% 以上时通知，不显示账号邮箱。
- **菜单栏显示模式（`trayMode`）**：多槽位并排 / 仅最低剩余额度 / 仅 1 号槽。
- **Rex 终端面板（`showTerminals`）**：自动（未安装 Rex 时隐藏）/ 始终显示 / 隐藏。

---

## 开源协议

[MIT](LICENSE)
