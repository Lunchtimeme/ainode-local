#!/usr/bin/env python3
"""Start or stop one allowlisted AINode Compose service over a private socket.

The manager container has no Docker socket. A user systemd unit can run this
helper on the host, with the repository as cwd; it listens on
data/memory-manager/control.sock (mode 0600). Protocol: one newline-terminated
JSON object {"name": <service>, "action": "start"|"stop"} per connection and
one newline-terminated {"ok": <bool>} reply. No command output or details leave
this process.
"""

import errno
import json
import os
import re
import signal
import socket
import stat
import subprocess
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[1]
SOCKET_PATH = REPO_ROOT / "data" / "memory-manager" / "control.sock"

# Kept in sync with docker/memory-manager/stack.go; only these names are legal.
ALLOWED_SERVICES = frozenset(
    {
        "reverseproxy",
        "openwebui",
        "chroma",
        "kokoro-fastapi",
        "searxng",
        "crawl4ai",
        "hindsight",
        "hindsight-decider",
    }
)
ALLOWED_ACTIONS = frozenset({"start", "stop"})

MAX_REQUEST_BYTES = 4096
CLIENT_TIMEOUT_SECONDS = 5.0
PROBE_TIMEOUT_SECONDS = 10.0
COMMAND_TIMEOUT_SECONDS = 120.0
POLL_TIMEOUT_SECONDS = 0.25
CONTAINER_ID_RE = re.compile(r"(?:[0-9a-f]{12}|[0-9a-f]{64})\Z")
REPLY_TRUE = b'{"ok":true}\n'
REPLY_FALSE = b'{"ok":false}\n'


def _run_command(argv, timeout):
    if not argv or any(type(arg) is not str for arg in argv):
        return None
    try:
        return subprocess.run(
            list(argv),
            cwd=str(REPO_ROOT),
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            text=True,
            encoding="utf-8",
            errors="replace",
            timeout=timeout,
            check=False,
        )
    except (OSError, subprocess.SubprocessError):
        return None


class ServiceController:
    """Translate a validated request into a fixed Docker command line."""

    def __init__(self, runner=None):
        self._runner = _run_command if runner is None else runner
        self._start_no_deps = None

    def _run(self, argv, timeout):
        try:
            return self._runner(list(argv), timeout)
        except (OSError, subprocess.SubprocessError):
            return None

    @staticmethod
    def _ok(result):
        return result is not None and getattr(result, "returncode", None) == 0

    @staticmethod
    def _stdout(result):
        if result is None:
            return ""
        output = getattr(result, "stdout", "")
        return output if isinstance(output, str) else ""

    def _compose_start_has_no_deps(self):
        if self._start_no_deps is None:
            probe = self._run(
                ["docker", "compose", "start", "--help"],
                PROBE_TIMEOUT_SECONDS,
            )
            self._start_no_deps = self._ok(probe) and (
                "--no-deps" in self._stdout(probe).split()
            )
        return self._start_no_deps

    def _container_id(self, name):
        result = self._run(
            ["docker", "compose", "ps", "--all", "-q", name],
            PROBE_TIMEOUT_SECONDS,
        )
        if not self._ok(result):
            return None
        lines = [
            line.strip()
            for line in self._stdout(result).splitlines()
            if line.strip()
        ]
        if len(lines) != 1:
            return None
        candidate = lines[0]
        if CONTAINER_ID_RE.fullmatch(candidate) is None:
            return None
        return candidate

    def _by_container_id(self, verb, name):
        container_id = self._container_id(name)
        if container_id is None:
            return False
        result = self._run(
            ["docker", verb, container_id],
            COMMAND_TIMEOUT_SECONDS,
        )
        return self._ok(result)

    def apply(self, name, action):
        if type(name) is not str or type(action) is not str:
            return False
        if name not in ALLOWED_SERVICES or action not in ALLOWED_ACTIONS:
            return False
        if action == "start":
            if self._compose_start_has_no_deps():
                result = self._run(
                    ["docker", "compose", "start", "--no-deps", name],
                    COMMAND_TIMEOUT_SECONDS,
                )
                return self._ok(result)
            return self._by_container_id("start", name)
        return self._by_container_id("stop", name)


def _unique_object(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise ValueError("duplicate key")
        obj[key] = value
    return obj


def parse_request(raw):
    if not isinstance(raw, (bytes, bytearray)):
        return None
    raw = bytes(raw)
    if not raw or len(raw) > MAX_REQUEST_BYTES or not raw.endswith(b"\n"):
        return None
    body = raw[:-1]
    if b"\r" in body or b"\n" in body:
        return None
    try:
        text = body.decode("utf-8")
        payload = json.loads(text, object_pairs_hook=_unique_object)
    except (UnicodeDecodeError, ValueError, TypeError, RecursionError):
        return None
    if type(payload) is not dict or set(payload) != {"name", "action"}:
        return None
    name = payload["name"]
    action = payload["action"]
    if type(name) is not str or type(action) is not str:
        return None
    if name not in ALLOWED_SERVICES or action not in ALLOWED_ACTIONS:
        return None
    return name, action


def _read_request(conn):
    data = bytearray()
    while True:
        if len(data) > MAX_REQUEST_BYTES:
            return None
        remaining = MAX_REQUEST_BYTES + 1 - len(data)
        if remaining <= 0:
            return None
        try:
            chunk = conn.recv(min(1024, remaining))
        except (OSError, TimeoutError):
            return None
        if not chunk:
            return None
        data.extend(chunk)
        newline = data.find(b"\n")
        if newline != -1:
            if len(data) > MAX_REQUEST_BYTES or data[newline + 1 :]:
                return None
            return bytes(data[: newline + 1])
        if len(data) > MAX_REQUEST_BYTES:
            return None


def _handle_connection(conn, controller):
    ok = False
    try:
        try:
            conn.settimeout(CLIENT_TIMEOUT_SECONDS)
            raw = _read_request(conn)
            if raw is not None:
                request = parse_request(raw)
                if request is not None:
                    try:
                        ok = controller.apply(*request) is True
                    except Exception:
                        ok = False
        except OSError:
            ok = False
        try:
            conn.sendall(REPLY_TRUE if ok else REPLY_FALSE)
        except OSError:
            pass
    finally:
        try:
            conn.close()
        except OSError:
            pass


class ControlServer:
    def __init__(self, socket_path=SOCKET_PATH, controller=None):
        self.socket_path = Path(socket_path)
        self.controller = (
            ServiceController() if controller is None else controller
        )
        self._socket = None
        self._bound_identity = None
        self._stopped = False

    @staticmethod
    def _ensure_parent(parent):
        if not os.path.lexists(parent):
            old_umask = os.umask(0o077)
            try:
                parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            finally:
                os.umask(old_umask)
        info = os.lstat(parent)
        if not stat.S_ISDIR(info.st_mode):
            raise RuntimeError("unsafe control socket directory")

    def _clear_stale_socket(self):
        path = self.socket_path
        try:
            info = os.lstat(path)
        except FileNotFoundError:
            return
        if not stat.S_ISSOCK(info.st_mode):
            raise RuntimeError("control socket path is not a socket")
        if info.st_uid != os.getuid():
            raise RuntimeError("control socket is not owned by this user")
        probe = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        probe.settimeout(0.5)
        try:
            probe.connect(str(path))
        except OSError as exc:
            if exc.errno not in (errno.ECONNREFUSED, errno.ENOENT):
                raise RuntimeError("control socket is not replaceable") from exc
            try:
                again = os.lstat(path)
            except FileNotFoundError:
                return
            if (again.st_dev, again.st_ino) == (
                info.st_dev,
                info.st_ino,
            ) and stat.S_ISSOCK(again.st_mode):
                os.unlink(path)
            return
        else:
            raise RuntimeError("control socket is already active")
        finally:
            probe.close()

    def bind(self):
        if self._socket is not None:
            raise RuntimeError("server already bound")
        parent = self.socket_path.parent
        self._ensure_parent(parent)
        self._clear_stale_socket()
        old_umask = os.umask(0o177)
        server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        bound = False
        identity = None
        try:
            server.bind(str(self.socket_path))
            bound = True
            info = os.lstat(self.socket_path)
            identity = (info.st_dev, info.st_ino)
            os.chmod(self.socket_path, 0o600)
            info = os.lstat(self.socket_path)
            if (
                (info.st_dev, info.st_ino) != identity
                or not stat.S_ISSOCK(info.st_mode)
                or stat.S_IMODE(info.st_mode) != 0o600
                or info.st_uid != os.getuid()
            ):
                raise RuntimeError("unsafe control socket")
            server.listen(16)
        except BaseException:
            server.close()
            if bound:
                try:
                    stale = os.lstat(self.socket_path)
                    if stat.S_ISSOCK(stale.st_mode) and (
                        stale.st_uid == os.getuid()
                    ):
                        os.unlink(self.socket_path)
                except OSError:
                    pass
            raise
        finally:
            os.umask(old_umask)
        self._socket = server
        self._bound_identity = identity
        self._stopped = False
        return self

    def serve_forever(self):
        if self._socket is None:
            raise RuntimeError("server is not bound")
        self._socket.settimeout(POLL_TIMEOUT_SECONDS)
        while not self._stopped:
            try:
                conn, _ = self._socket.accept()
            except (socket.timeout, TimeoutError):
                continue
            except OSError:
                if self._stopped:
                    break
                raise
            _handle_connection(conn, self.controller)

    def close(self):
        self._stopped = True
        sock = self._socket
        self._socket = None
        if sock is not None:
            try:
                sock.close()
            except OSError:
                pass
        identity = self._bound_identity
        self._bound_identity = None
        if identity is not None:
            try:
                info = os.lstat(self.socket_path)
                if stat.S_ISSOCK(info.st_mode) and (
                    info.st_dev,
                    info.st_ino,
                ) == identity:
                    os.unlink(self.socket_path)
            except OSError:
                pass


def main():
    server = ControlServer(SOCKET_PATH, ServiceController())

    def stop(signum, frame):
        raise SystemExit(0)

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    try:
        server.bind()
        server.serve_forever()
    except SystemExit:
        raise
    except Exception:
        return 1
    finally:
        server.close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
