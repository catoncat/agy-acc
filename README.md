# agy-acc

English · [简体中文](README.zh-CN.md)

**Multi-account isolation, zero-prompt macOS Keychain helper, live quota monitor, and native [Metrix.Bar](https://metrix.bar/) dashboard & desktop widgets for the Antigravity CLI (`agy`).**

- **True concurrent accounts** — Run Slot #1 (`agy`), Slot #2 (`agy2`), Slot #3 (`agy3`), … side by side in separate terminals without logging out or switching global credentials.
- **Zero disk bloat** — All slots share the single `agy` binary and symlink your skills, rules, MCP configs, `.gitconfig`, `.ssh`, and `.codex`. A fresh slot takes ~36 KB.
- **Zero Keychain password popups (even across reboots)** — Isolated slots store tokens in `~/.agy-N/Library/Keychains/agy-slot.keychain-db` symlinked from `login.keychain-db`, bypassing macOS's `SecKeychainUnlock` quirk on non-primary `login.keychain-db` files, with automatic pre-unlock in every `agy<N>` launcher.
- **Auto-finishing OAuth sign-in** — `agy-acc add` and `agy-acc login <slot>` detect browser sign-in automatically, close the temporary `agy` process, capture the slot, and push live quota updates—no manual `Ctrl+C` needed.
- **Zero proxy, 100% direct official traffic** — Talks directly to official Antigravity / Google CloudCode OAuth endpoints; credentials stay in local macOS Keychains and `0600` `~/.gemini/agy-acc/slots.json` and are never exposed by the loopback HTTP/WebSocket API.
- **First-class Metrix.Bar plugin & widgets** — Includes [`dashboards/antigravity.bar`](dashboards/antigravity.bar) with live WebSocket updates, per-slot tier badges, refill-pace tick marks, customizable menu bar display, `Cmd+1..9` launcher shortcuts, optional Rex terminal controls, and native macOS `small` / `medium` / `large` desktop widgets.

---

## Install

### Quick install (macOS, requires Go 1.25+)

```bash
curl -fsSL https://raw.githubusercontent.com/catoncat/agy-acc/main/scripts/install.sh | bash
```

Or build from a local clone:

```bash
git clone https://github.com/catoncat/agy-acc.git
cd agy-acc
make service
```

Make sure `~/.local/bin` is on your `PATH`:

```bash
export PATH="$HOME/.local/bin:$PATH"
```

---

## Quick Start

```bash
# 1. Import your existing primary `agy` sign-in as Slot #1
agy-acc capture

# 2. Add a 2nd (or 3rd, 4th...) Google account in an isolated slot
agy-acc add

# 3. Check live Gemini and Claude & GPT quotas across all slots
agy-acc status

# 4. Run multiple accounts concurrently in different terminals
agy     # Slot #1 (primary ~)
agy2    # Slot #2 (isolated ~/.agy-2)
agy3    # Slot #3 (isolated ~/.agy-3)
```

---

## CLI Reference

| Command | Description |
| :--- | :--- |
| `agy-acc [status\|usage] [-r] [--json]` | Show all configured slots, live Gemini & Claude/GPT quota bars, and optional Rex panes (`-r` forces upstream refresh) |
| `agy-acc add [label]` | Sign into a new Google account in the next isolated slot (`~/.agy-N`) and generate `agy<N>` |
| `agy-acc login <slot> [label]` | Re-authenticate or replace the account in `<slot>` (auto-saves once browser OAuth completes) |
| `agy-acc swap <slotA> <slotB>` | Swap two slot numbers and re-sync their Keychains |
| `agy-acc use <slot>` | Switch Slot #1's primary macOS Keychain to a saved slot |
| `agy-acc capture [slot] [label]` | Save the current primary Keychain session into a slot |
| `agy-acc label <slot> <label>` | Rename an account slot |
| `agy-acc remove <slot>` | Remove a slot from `slots.json` (preserves `~/.agy-N` conversation history) |
| `agy-acc service <install\|uninstall\|restart\|status\|logs>` | Manage the macOS LaunchAgent (`dev.agy-acc.daemon`) listening on `127.0.0.1:18991` |
| `agy-acc doctor [--fix] [--json]` | Diagnose and auto-repair Keychain symlinks, stale `com.apple.security.plist`, launchers, and daemon health |
| `agy-acc daemon [--addr 127.0.0.1:18991]` | Run the loopback HTTP + WebSocket helper in the foreground |
| `agy-acc version` | Print CLI version and commit |

### Environment Overrides

| Variable | Default | Purpose |
| :--- | :--- | :--- |
| `AGY_ACC_ADDR` | `127.0.0.1:18991` | Loopback listen/connect address |
| `AGY_ACC_HOME` | `$HOME` | Primary home directory override |
| `AGY_ACC_DATA_DIR` | `~/.gemini/agy-acc` | Directory for `slots.json` and `daemon.log` |
| `AGY_ACC_BIN_DIR` | `~/.local/bin` | Directory for `agy<N>` launcher scripts |
| `AGY_BIN` | auto-detected | Path to the official `agy` binary |
| `REX_BIN` | auto-detected (optional) | Path to optional Rex terminal CLI |

---

## Metrix.Bar Plugin & Desktop Widgets

The companion dashboard lives at [`dashboards/antigravity.bar`](dashboards/antigravity.bar) (Metrix.Bar `.bar` v0, `widget="true"`).

### Install in Metrix.Bar

1. Make sure the local helper daemon is running:
   ```bash
   agy-acc service install
   ```
2. Import [`dashboards/antigravity.bar`](dashboards/antigravity.bar) directly in Metrix.Bar (**Import `.bar` file**), or open the direct install link:
   ```text
   metrixbar://install?url=https%3A%2F%2Fraw.githubusercontent.com%2Fcatoncat%2Fagy-acc%2Fmain%2Fdashboards%2Fantigravity.bar
   ```
3. *(Optional)* Add a **Small**, **Medium**, or **Large** desktop widget via macOS Widgets → **Metrix.Bar** → **Antigravity**.

### Configurable Dashboard Inputs

- **Helper URL** (`helperUrl`): Defaults to `http://127.0.0.1:18991`.
- **Quota alerts** (`quotaAlerts`): Off by default. Notify when a slot’s lowest available quota drops to 10% or less or recovers above 10%. Notifications omit account emails.
- **Menu Bar Display** (`trayMode`):
  - `multi` — Compact multi-slot view (`#1 100% · #2 84% · #3 100%`)
  - `lowest` — Show only the tightest remaining quota bucket
  - `primary` — Show Slot #1's Gemini & Claude/GPT quotas
- **Rex Terminals Section** (`showTerminals`): `auto` (hidden unless Rex is installed), `always`, or `never`.

---

## How Isolation Works

```text
~/.gemini/agy-acc/slots.json          # 0600 local slot store (never sent over HTTP/WS)
~/Library/Keychains/login.keychain-db # Slot #1 (primary macOS Keychain, untouched by Slot >= 2)

~/.agy-2/                             # Slot #2 (~36 KB baseline)
├── Library/Keychains/
│   ├── agy-slot.keychain-db          # Empty-password, no-timeout Keychain (unlockable across reboots)
│   └── login.keychain-db -> agy-slot.keychain-db
├── .zshenv / .profile                # Immediately restores primary HOME for child shells (git, ssh, go, etc.)
└── .gemini/
    ├── config -> ~/.gemini/config    # Shared skills, rules, hooks, MCP configs
    └── antigravity-cli/              # Per-slot isolated conversations & brain state
```

---

## Security & Privacy

- Loopback only (`127.0.0.1:18991`).
- OAuth tokens (`RawValue`) are stripped from every HTTP and WebSocket response struct (`AccountView`).
- All isolated directory operations use Go's kernel-confined `os.OpenRoot` to prevent symlink escapes into the primary Keychain.

---

## License

[MIT](LICENSE)
