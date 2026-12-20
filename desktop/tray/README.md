# AINode tray client (optional)

A small StatusNotifierItem client for the AINode manager API. It is independent
of the Compose stack: nothing starts it automatically and removing it does not
affect any service. It speaks only to the loopback manager API at
`http://127.0.0.1:8787`; it does not access the Docker socket, run a shell, or
start/stop containers itself.

Menu entries:

- **Start AINode**, **Stop AINode** — run configured local executables directly.
- **Load Strata**, **Unload Strata** — POST `{"action":"load"|"unload","name":"strata"}`.
- **Release GPU** — POST `{"action":"release","name":"strata"}`.
- **Pause**, **Resume** — POST `{"action":"pause"|"resume","name":"strata"}`.
- **Open Dashboard** — opens the configured dashboard URL in the default browser.

All requests are asynchronous; slow networks or actions never block the menu.
The manager is polled every 3 seconds and actions trigger an immediate refresh.
If the manager or its key file is unavailable, the tooltip explains why and the
manager-dependent entries are disabled.

## Build

Dependencies are the pkg-config modules `gio-2.0`, `dbusmenu-glib-0.4`,
`json-c`, `libcurl` and `cairo`, plus a C compiler and `pkg-config`.

Package names for common distributions (use the equivalents for your system):

- Arch: `base-devel pkgconf glib2 libdbusmenu-glib json-c curl cairo`
- Debian/Ubuntu: `build-essential pkg-config libglib2.0-dev libdbusmenu-glib-dev libjson-c-dev libcurl4-openssl-dev libcairo2-dev`
- Fedora: `gcc pkgconf-pkg-config glib2-devel libdbusmenu-glib-devel json-c-devel libcurl-devel cairo-devel`

Build in this directory:

```
cd desktop/tray
make
```

The binary is `desktop/tray/ainode-tray`. `make test` compile-checks it with
warnings as errors and removes the test binary; `make clean` removes build
output. The binary is ignored by Git. Nothing is installed automatically.

Run it from a desktop session with a StatusNotifierItem host (for example KDE
Plasma; GNOME needs an AppIndicator extension):

```
./desktop/tray/ainode-tray
```

## Setup

### Manager key

The tray reads the bearer token from a local private file:

- Path: `$AINODE_MANAGER_KEY_FILE`, or `~/.config/ainode/manager.key` by default.
- The path must be absolute (a leading `~/` is expanded).
- The file must be a regular file (not a symlink), owned by you, with no group
  or other permissions — mode `0600` is expected.
- Contents: a single-line token (trimmed; ASCII printable characters, no spaces).
- It is read for each request, so rotating the file takes effect on the next
  poll or action. The token is never placed in argv, logged, or shown in the UI.

From the repository root, install the manager's generated key with private
permissions:

```
install -d -m 700 ~/.config/ainode
install -m 600 data/memory-manager/manager.key ~/.config/ainode/manager.key
```

Use the manager's real bearer token from `data/memory-manager/manager.key`;
never install a placeholder value.

The tray sends `Authorization: Bearer <token>` with both
`GET /api/status` and `POST /api/action`. It refuses to use a key file with
group/other bits set and reports the reason in the tooltip.

### Tray configuration

Copy `tray.conf.example` to `~/.config/ainode/tray.conf`, or point
`AINODE_TRAY_CONFIG` at another key=value file:

```
start_ainode=/absolute/path/to/ainode-start
stop_ainode=/absolute/path/to/ainode-stop
dashboard_url=http://127.0.0.1:8787/
```

- `start_ainode` and `stop_ainode` are fixed executable paths, not commands.
  They must be absolute paths to regular executable files. They are launched
  with no arguments, directly through GLib subprocesses — no shell, eval, or
  string splitting is used. Stdout/stderr are discarded and a non-zero exit is
  shown in the tooltip. Leave a key unset or empty to disable that entry. A
  path containing invalid executable configuration disables the entry and is
  reported in the tooltip.
- `dashboard_url` defaults to `http://127.0.0.1:8787/`. Only `http://` and
  `https://` URLs are accepted. The address is opened with the desktop's
  default URI handler.

The config file is read once at startup; restart the tray after editing it.
Lines beginning with `#` are comments; values are literal (no quoting or shell
expansion).

## Status API and icon

`GET /api/status` is expected to return:

```
{
  "total_mib": 16384,
  "used_mib": 2048,
  "reserve_mib": 512,
  "available_mib": 13824,
  "committed_mib": 2048,
  "paused": false,
  "backends": [{"name": "strata", "state": "ready", "active": false}]
}
```

`backends[].state` is one of `ready`, `busy`, `unloaded`, `loading`,
`unloading`, or `unknown`. The icon is static, even when paused:

- Grey: manager offline or status unavailable (see the tooltip).
- Green bottom chevron: online, no model VRAM committed. Parked RAM and desktop use don't count.
- Two orange chevrons: a model is loaded or loading, with headroom.
- All red: with a model committed, measured use or committed peaks reach 75% of VRAM after the safety reserve.

The tooltip shows VRAM figures, Strata state, pause state and the last error.

## Autostart

Copy the example desktop entry and replace `Exec` with the absolute path to the
built binary:

```
install -d -m 755 ~/.config/autostart
cp desktop/tray/ainode-tray.desktop.example ~/.config/autostart/ainode-tray.desktop
# edit the Exec= line to the absolute path of ainode-tray
```

The resulting file is a normal XDG autostart entry:

```
[Desktop Entry]
Type=Application
Name=AINode Tray
Comment=Optional AINode status notifier client
Exec=/absolute/path/to/ainode-tray
Terminal=false
NoDisplay=true
X-GNOME-Autostart-enabled=true
```

To disable autostart, remove the copied file or set `Hidden=true` in it. The
tray has no install target and makes no system-wide changes.

## Permissions

- `~/.config/ainode/manager.key`: owned by your user, regular file, mode
  `0600` (no group/other access). Do not put the token in environment
  variables, command lines, repository files, or documentation.
- `~/.config/ainode/tray.conf`: contains only paths/URLs, no credentials;
  `0600` or `0644` are both fine. Keep it writable only by your user.
- Executables named by `start_ainode`/`stop_ainode`: absolute regular files
  that are executable by your user; keep them writable only by trusted users.
- `~/.config/autostart/ainode-tray.desktop`: user-owned personal autostart
  entry; no root permissions are needed anywhere.

## Scope and limits

The binary only uses `http://127.0.0.1:8787/api/status` and
`http://127.0.0.1:8787/api/action`; HTTP proxies and redirects are disabled.
There is no Docker socket access, no metrics scraping, and no persistent state.
It exits non-zero only when it cannot connect to the session D-Bus or register
its StatusNotifierItem object. Configuration and API errors are reported in the
tooltip instead of blocking the UI.
