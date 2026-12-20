"""Unit tests for scripts/manager-service-control.py.

No Docker command is executed: command runners are in-memory fakes and the
Unix socket tests use temporary directories only.
"""

import importlib.util
import json
import os
import re
import socket
import stat
import subprocess
import sys
import tempfile
import threading
import unittest
from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
from pathlib import Path
from types import SimpleNamespace
from unittest import mock


REPO_ROOT = Path(__file__).resolve().parents[1]
SCRIPT_PATH = REPO_ROOT / "scripts" / "manager-service-control.py"
STACK_GO_PATH = REPO_ROOT / "docker" / "memory-manager" / "stack.go"
SOCKET_RELATIVE_PATH = Path("data") / "memory-manager" / "control.sock"


def _load_module():
    name = "manager_service_control_under_test"
    spec = importlib.util.spec_from_file_location(name, SCRIPT_PATH)
    if spec is None or spec.loader is None:
        raise AssertionError("cannot load manager-service-control.py")
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    try:
        spec.loader.exec_module(module)
    finally:
        sys.modules.pop(name, None)
    return module


def _result(returncode=0, stdout=""):
    return SimpleNamespace(returncode=returncode, stdout=stdout)


class FakeRunner:
    def __init__(self, handler=None):
        self.calls = []
        self._handler = handler

    def __call__(self, argv, timeout):
        self.calls.append((list(argv), timeout))
        if self._handler is None:
            return _result()
        result = self._handler(list(argv))
        if isinstance(result, BaseException):
            raise result
        return result


class RecordingController:
    def __init__(self, result=True):
        self.result = result
        self.calls = []

    def apply(self, name, action):
        self.calls.append((name, action))
        if isinstance(self.result, BaseException):
            raise self.result
        return self.result


class ServiceAllowlistTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.module = _load_module()

    def test_allowlist_matches_stack_go_service_names(self):
        text = STACK_GO_PATH.read_text(encoding="utf-8")
        names = set(
            re.findall(r'"([a-z0-9-]+)"\s*:\s*"\d+"', text)
        )
        self.assertEqual(
            names,
            {
                "reverseproxy",
                "openwebui",
                "chroma",
                "kokoro-fastapi",
                "searxng",
                "crawl4ai",
                "hindsight",
                "hindsight-decider",
            },
        )
        self.assertEqual(names, set(self.module.ALLOWED_SERVICES))
        self.assertEqual(
            self.module.ALLOWED_ACTIONS,
            frozenset({"start", "stop"}),
        )

    def test_non_allowlisted_services_are_rejected(self):
        for name in (
            "ollama",
            "comfyui",
            "strata",
            "muse",
            "memory-manager",
            "reverseproxy2",
            "",
        ):
            self.assertNotIn(name, self.module.ALLOWED_SERVICES)

    def test_paths_are_repo_relative(self):
        self.assertEqual(self.module.REPO_ROOT, SCRIPT_PATH.parents[1])
        self.assertEqual(
            self.module.SOCKET_PATH,
            self.module.REPO_ROOT / SOCKET_RELATIVE_PATH,
        )


class ParseRequestTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.module = _load_module()

    def test_all_allowlisted_names_and_actions_parse(self):
        for name in sorted(self.module.ALLOWED_SERVICES):
            for action in ("start", "stop"):
                raw = json.dumps(
                    {"name": name, "action": action}
                ).encode("utf-8") + b"\n"
                self.assertEqual(
                    self.module.parse_request(raw),
                    (name, action),
                )

    def test_whitespace_and_key_order_are_accepted(self):
        raw = b' \t{"action":"stop","name":"searxng"} \n'
        self.assertEqual(
            self.module.parse_request(raw),
            ("searxng", "stop"),
        )
        self.assertEqual(
            self.module.parse_request(bytearray(raw)),
            ("searxng", "stop"),
        )

    def test_invalid_requests_are_rejected(self):
        long_padding = b"[" * 5000
        cases = [
            b"\n",
            b" \n",
            b"{}\n",
            b"[]\n",
            b'"searxng"\n',
            b"null\n",
            b"123\n",
            b"{not json}\n",
            b'{"name":"searxng"}\n',
            b'{"action":"start"}\n',
            b'{"name":"searxng","action":"start","extra":1}\n',
            b'{"name":"searxng","action":"start","name":"searxng"}\n',
            b'{"name":"searxng","name":"searxng","action":"start"}\n',
            b'{"name":"searxng","action":"start","pad":{"x":1,"x":2}}\n',
            b'{"name":"ollama","action":"start"}\n',
            b'{"name":"comfyui","action":"stop"}\n',
            b'{"name":"memory-manager","action":"start"}\n',
            b'{"name":"Searxng","action":"start"}\n',
            b'{"name":"searxng","action":"restart"}\n',
            b'{"name":"searxng","action":"up"}\n',
            b'{"name":"searxng","action":"down"}\n',
            b'{"name":"searxng","action":"START"}\n',
            b'{"name":"searxng; id","action":"start"}\n',
            b'{"name":"searxng\\u0000","action":"start"}\n',
            b'{"name":123,"action":"start"}\n',
            b'{"name":"searxng","action":true}\n',
            b'{"name":null,"action":null}\n',
            b'{"name":"searxng","action":"start"}\r\n',
            b'{"name":"searxng","action":"start"}',
            b'{"name":"searxng","action":"start"}\n\n',
            b'{"name":"searxng","action":"start"}\nextra\n',
            b"\xff\n",
            long_padding + b"\n",
            b'{"name":"searxng","action":"start","pad":"'
            + (b"a" * 4096)
            + b'"}\n',
        ]
        for raw in cases:
            with self.subTest(raw=raw[:80]):
                self.assertIsNone(self.module.parse_request(raw))

    def test_non_bytes_values_are_rejected(self):
        for value in (None, "searxng", 1, object()):
            with self.subTest(value=value):
                self.assertIsNone(self.module.parse_request(value))


class ControllerTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.module = _load_module()

    def test_start_prefers_compose_no_deps_when_supported(self):
        def handler(argv):
            if argv == ["docker", "compose", "start", "--help"]:
                return _result(
                    0,
                    "Start services\n  --no-deps   Do not start dependencies\n",
                )
            return _result(0, "SECRET-OUTPUT\n")

        runner = FakeRunner(handler)
        controller = self.module.ServiceController(runner)

        self.assertIs(controller.apply("openwebui", "start"), True)
        self.assertEqual(
            [argv for argv, _ in runner.calls],
            [
                ["docker", "compose", "start", "--help"],
                ["docker", "compose", "start", "--no-deps", "openwebui"],
            ],
        )
        self.assertTrue(all(timeout > 0 for _, timeout in runner.calls))

        self.assertIs(controller.apply("chroma", "start"), True)
        self.assertEqual(
            [argv for argv, _ in runner.calls][-1],
            ["docker", "compose", "start", "--no-deps", "chroma"],
        )
        self.assertEqual(len(runner.calls), 3)

    def test_start_falls_back_to_ps_and_single_id_start(self):
        container_id = "a" * 64

        def handler(argv):
            if argv == ["docker", "compose", "start", "--help"]:
                return _result(0, "Start services\n  --wait\n")
            if argv == ["docker", "compose", "ps", "--all", "-q", "searxng"]:
                return _result(0, container_id + "\n")
            if argv == ["docker", "start", container_id]:
                return _result(0, "")
            return _result(99, "unexpected")

        runner = FakeRunner(handler)
        controller = self.module.ServiceController(runner)
        self.assertIs(controller.apply("searxng", "start"), True)
        self.assertEqual(
            [argv for argv, _ in runner.calls],
            [
                ["docker", "compose", "start", "--help"],
                ["docker", "compose", "ps", "--all", "-q", "searxng"],
                ["docker", "start", container_id],
            ],
        )

    def test_start_falls_back_when_help_probe_fails(self):
        for failure in (
            OSError("no docker"),
            subprocess.TimeoutExpired(["docker"], 1),
            _result(1, "--no-deps"),
            None,
        ):
            with self.subTest(failure=repr(failure)):

                def handler(argv):
                    if argv[:4] == ["docker", "compose", "start", "--help"]:
                        return failure
                    if argv[:3] == ["docker", "compose", "ps"]:
                        return _result(0, "0123456789ab\n")
                    if argv == ["docker", "start", "0123456789ab"]:
                        return _result(0)
                    return _result(99)

                runner = FakeRunner(handler)
                controller = self.module.ServiceController(runner)
                self.assertIs(controller.apply("hindsight", "start"), True)
                self.assertEqual(
                    [argv for argv, _ in runner.calls][-2:],
                    [
                        [
                            "docker",
                            "compose",
                            "ps",
                            "--all",
                            "-q",
                            "hindsight",
                        ],
                        ["docker", "start", "0123456789ab"],
                    ],
                )

    def test_start_does_not_fall_back_when_compose_start_fails(self):
        calls = []

        def handler(argv):
            if argv == ["docker", "compose", "start", "--help"]:
                return _result(0, "--no-deps\n")
            if argv[:3] == ["docker", "compose", "start"]:
                calls.append(argv)
                return _result(1, "SECRET-ERROR\n")
            calls.append(argv)
            return _result(0)

        runner = FakeRunner(handler)
        controller = self.module.ServiceController(runner)
        self.assertIs(controller.apply("crawl4ai", "start"), False)
        self.assertEqual(
            [argv for argv, _ in runner.calls],
            [
                ["docker", "compose", "start", "--help"],
                ["docker", "compose", "start", "--no-deps", "crawl4ai"],
            ],
        )

    def test_stop_uses_ps_and_single_id_stop_only(self):
        container_id = "0123456789abcdef" * 4

        def handler(argv):
            if argv == [
                "docker",
                "compose",
                "ps",
                "--all",
                "-q",
                "kokoro-fastapi",
            ]:
                return _result(0, "  " + container_id + "  \n\n")
            if argv == ["docker", "stop", container_id]:
                return _result(0, "")
            return _result(99, "unexpected")

        runner = FakeRunner(handler)
        controller = self.module.ServiceController(runner)
        self.assertIs(controller.apply("kokoro-fastapi", "stop"), True)
        self.assertEqual(
            [argv for argv, _ in runner.calls],
            [
                [
                    "docker",
                    "compose",
                    "ps",
                    "--all",
                    "-q",
                    "kokoro-fastapi",
                ],
                ["docker", "stop", container_id],
            ],
        )
        self.assertNotIn(
            "compose",
            [argv[1] for argv, _ in runner.calls[1:] if len(argv) > 1],
        )

    def test_invalid_or_ambiguous_container_ids_never_run_docker(self):
        outputs = [
            "",
            "\n  \n",
            "a" * 64 + "\n" + "b" * 64 + "\n",
            "a" * 63 + "\n",
            "A" * 64 + "\n",
            "a" * 65 + "\n",
            "g" * 64 + "\n",
            "a" * 64 + "; id\n",
            "abc123def456 extra\n",
            "abc123def456\nABC123DEF456\n",
            "--help\n",
        ]
        for output in outputs:
            with self.subTest(output=output[:70]):

                def handler(argv, output=output):
                    if argv[:3] == ["docker", "compose", "ps"]:
                        return _result(0, output)
                    return _result(0)

                runner = FakeRunner(handler)
                controller = self.module.ServiceController(runner)
                self.assertIs(
                    controller.apply("hindsight-decider", "stop"),
                    False,
                )
                self.assertNotIn(
                    ["docker", "stop", output.strip()],
                    [argv for argv, _ in runner.calls],
                )
                self.assertTrue(
                    all(
                        argv[1] != "stop" if len(argv) > 1 else True
                        for argv, _ in runner.calls
                    )
                )

    def test_ps_failure_skips_container_command(self):
        for bad in (
            _result(1, "a" * 64 + "\n"),
            None,
            OSError("no docker"),
            subprocess.TimeoutExpired(["docker"], 1),
        ):
            with self.subTest(bad=repr(bad)):

                def handler(argv, bad=bad):
                    if argv[:3] == ["docker", "compose", "ps"]:
                        return bad
                    return _result(0)

                runner = FakeRunner(handler)
                controller = self.module.ServiceController(runner)
                self.assertIs(controller.apply("searxng", "stop"), False)
                self.assertEqual(len(runner.calls), 1)
                self.assertEqual(
                    runner.calls[0][0][:3],
                    ["docker", "compose", "ps"],
                )

    def test_container_start_stop_failure_returns_false(self):
        container_id = "0123456789ab"
        for action in ("start", "stop"):
            with self.subTest(action=action):

                def handler(argv, action=action):
                    if argv[:4] == ["docker", "compose", "start", "--help"]:
                        return _result(0, "")
                    if argv[:3] == ["docker", "compose", "ps"]:
                        return _result(0, container_id + "\n")
                    if argv == ["docker", action, container_id]:
                        return _result(1, "SECRET\n")
                    return _result(99)

                runner = FakeRunner(handler)
                controller = self.module.ServiceController(runner)
                self.assertIs(
                    controller.apply("reverseproxy", action),
                    False,
                )
                self.assertEqual(
                    runner.calls[-1][0],
                    ["docker", action, container_id],
                )

    def test_bad_inputs_never_invoke_runner(self):
        bad_inputs = [
            ("ollama", "start"),
            ("comfyui", "stop"),
            ("strata", "start"),
            ("muse", "start"),
            ("memory-manager", "start"),
            ("searxng", "restart"),
            ("searxng", "up"),
            ("searxng", "down"),
            ("searxng", "remove"),
            ("searxng", ""),
            ("", "start"),
            ("Searxng", "start"),
            ("searxng; id", "start"),
            ("searxng\n", "start"),
            (None, "start"),
            (123, "start"),
            (["searxng"], "stop"),
            ("searxng", None),
            ("searxng", 1),
            ("searxng", ["stop"]),
        ]
        for name, action in bad_inputs:
            with self.subTest(name=name, action=action):
                runner = FakeRunner(lambda argv: _result(0))
                controller = self.module.ServiceController(runner)
                self.assertIs(controller.apply(name, action), False)
                self.assertEqual(runner.calls, [])


class RunCommandTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.module = _load_module()

    def test_default_runner_uses_argv_without_shell_and_repo_cwd(self):
        fake = SimpleNamespace(returncode=0, stdout="ok")
        with mock.patch.object(
            self.module.subprocess, "run", return_value=fake
        ) as run:
            got = self.module._run_command(
                ["docker", "compose", "start", "--help"], 10
            )
        self.assertIs(got, fake)
        run.assert_called_once()
        args, kwargs = run.call_args
        self.assertEqual(
            args[0],
            ["docker", "compose", "start", "--help"],
        )
        self.assertEqual(kwargs["cwd"], str(self.module.REPO_ROOT))
        self.assertEqual(kwargs["stdin"], self.module.subprocess.DEVNULL)
        self.assertEqual(kwargs["stdout"], self.module.subprocess.PIPE)
        self.assertEqual(kwargs["stderr"], self.module.subprocess.DEVNULL)
        self.assertEqual(kwargs["timeout"], 10)
        self.assertIs(kwargs["check"], False)
        self.assertIs(kwargs["text"], True)
        self.assertNotIn("shell", kwargs)

    def test_default_runner_rejects_bad_argv_and_catches_errors(self):
        with mock.patch.object(self.module.subprocess, "run") as run:
            self.assertIsNone(self.module._run_command([], 10))
            self.assertIsNone(
                self.module._run_command(["docker", 1], 10)
            )
            run.assert_not_called()

        for error in (
            OSError("missing"),
            subprocess.TimeoutExpired(["docker"], 1),
        ):
            with self.subTest(error=type(error).__name__):
                with mock.patch.object(
                    self.module.subprocess, "run", side_effect=error
                ):
                    self.assertIsNone(
                        self.module._run_command(["docker"], 10)
                    )


class ControlServerTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.module = _load_module()

    def _start_server(self, controller):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = (
            Path(tmp.name)
            / "data"
            / "memory-manager"
            / "control.sock"
        )
        server = self.module.ControlServer(path, controller)
        server.bind()
        thread = threading.Thread(
            target=server.serve_forever,
            daemon=True,
        )
        thread.start()

        def stop():
            server.close()
            thread.join(2.0)
            if thread.is_alive():
                raise AssertionError("control server thread did not stop")

        self.addCleanup(stop)
        return server, path

    @staticmethod
    def _exchange(path, payload=None, shutdown_write=False):
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
            client.settimeout(2.0)
            client.connect(str(path))
            if payload is not None:
                client.sendall(payload)
            if shutdown_write:
                client.shutdown(socket.SHUT_WR)
            chunks = []
            while True:
                chunk = client.recv(4096)
                if not chunk:
                    break
                chunks.append(chunk)
            return b"".join(chunks)

    def _assert_reply(self, raw, expected):
        self.assertTrue(raw.endswith(b"\n"))
        self.assertEqual(raw, b'{"ok":true}\n' if expected else b'{"ok":false}\n')
        parsed = json.loads(raw.decode("utf-8"))
        self.assertEqual(parsed, {"ok": expected})
        self.assertEqual(list(parsed), ["ok"])

    def test_socket_permissions_and_cleanup(self):
        controller = RecordingController(True)
        server, path = self._start_server(controller)
        info = os.lstat(path)
        self.assertTrue(stat.S_ISSOCK(info.st_mode))
        self.assertEqual(stat.S_IMODE(info.st_mode), 0o600)
        parent_info = os.lstat(path.parent)
        self.assertTrue(stat.S_ISDIR(parent_info.st_mode))
        self.assertEqual(stat.S_IMODE(parent_info.st_mode), 0o700)
        server.close()
        self.assertFalse(os.path.lexists(path))
        server.close()

    def test_valid_requests_reply_only_ok(self):
        controller = RecordingController(True)
        _, path = self._start_server(controller)
        for name, action in (
            ("searxng", "start"),
            ("hindsight-decider", "stop"),
            ("reverseproxy", "start"),
        ):
            with self.subTest(name=name, action=action):
                payload = (
                    '{"name":"%s","action":"%s"}\n' % (name, action)
                ).encode("utf-8")
                reply = self._exchange(path, payload)
                self._assert_reply(reply, True)
        self.assertEqual(
            controller.calls,
            [
                ("searxng", "start"),
                ("hindsight-decider", "stop"),
                ("reverseproxy", "start"),
            ],
        )

    def test_controller_false_replies_false_without_details(self):
        controller = RecordingController(False)
        _, path = self._start_server(controller)
        reply = self._exchange(
            path,
            b'{"name":"crawl4ai","action":"stop"}\n',
        )
        self._assert_reply(reply, False)
        self.assertEqual(controller.calls, [("crawl4ai", "stop")])

    def test_invalid_requests_never_reach_controller(self):
        controller = RecordingController(True)
        _, path = self._start_server(controller)
        payloads = [
            b'{"name":"ollama","action":"start"}\n',
            b'{"name":"searxng","action":"restart"}\n',
            b'{"name":"searxng","action":"start","extra":1}\n',
            b'{"name":"searxng","name":"searxng","action":"start"}\n',
            b'{"name":"searxng"}\n',
            b"{not json}\n",
            b"[]\n",
            b"\n",
            b'{"name":"searxng","action":"start"}\n'
            b'{"name":"searxng","action":"stop"}\n',
            b" " * 4096 + b"\n",
        ]
        for payload in payloads:
            with self.subTest(payload=payload[:60]):
                reply = self._exchange(path, payload)
                self._assert_reply(reply, False)
        reply = self._exchange(
            path,
            b'{"name":"searxng","action":"start"}',
            shutdown_write=True,
        )
        self._assert_reply(reply, False)
        self.assertEqual(controller.calls, [])

        reply = self._exchange(
            path,
            b'{"name":"openwebui","action":"start"}\n',
        )
        self._assert_reply(reply, True)
        self.assertEqual(controller.calls, [("openwebui", "start")])

    def test_controller_exception_replies_false_and_server_stays_up(self):
        controller = RecordingController(RuntimeError("SECRET-DETAIL"))
        _, path = self._start_server(controller)
        stdout = StringIO()
        stderr = StringIO()
        with redirect_stdout(stdout), redirect_stderr(stderr):
            reply = self._exchange(
                path,
                b'{"name":"chroma","action":"start"}\n',
            )
        self._assert_reply(reply, False)
        self.assertNotIn(b"SECRET", reply)
        self.assertEqual(stdout.getvalue(), "")
        self.assertEqual(stderr.getvalue(), "")

        controller.result = True
        reply = self._exchange(
            path,
            b'{"name":"chroma","action":"start"}\n',
        )
        self._assert_reply(reply, True)
        self.assertEqual(
            controller.calls,
            [("chroma", "start"), ("chroma", "start")],
        )

    def test_runner_output_is_not_returned_to_client(self):
        container_id = "0123456789ab"

        def handler(argv):
            if argv[:3] == ["docker", "compose", "ps"]:
                return _result(0, container_id + "\n")
            if argv == ["docker", "stop", container_id]:
                return _result(0, "TOPSECRET-COMMAND-OUTPUT\n")
            return _result(99, "unexpected")

        controller = self.module.ServiceController(
            FakeRunner(handler)
        )
        _, path = self._start_server(controller)
        reply = self._exchange(
            path,
            b'{"name":"hindsight","action":"stop"}\n',
        )
        self._assert_reply(reply, True)
        self.assertNotIn(b"TOPSECRET", reply)

    def test_stale_socket_is_replaced(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "control.sock"
        stale = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        stale.bind(str(path))
        stale.close()
        self.assertTrue(stat.S_ISSOCK(os.lstat(path).st_mode))
        server = self.module.ControlServer(
            path, RecordingController(True)
        )
        self.addCleanup(server.close)
        server.bind()
        info = os.lstat(path)
        self.assertTrue(stat.S_ISSOCK(info.st_mode))
        # A filesystem may immediately reuse the stale socket's inode. Verify
        # that the replacement actually listens at the original path instead.
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as client:
            client.settimeout(1)
            client.connect(str(path))
        self.assertEqual(stat.S_IMODE(info.st_mode), 0o600)

    def test_active_socket_is_refused_and_preserved(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "control.sock"
        active = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.addCleanup(active.close)
        active.bind(str(path))
        active.listen(1)
        old_info = os.lstat(path)
        server = self.module.ControlServer(
            path, RecordingController(True)
        )
        self.addCleanup(server.close)
        with self.assertRaises(RuntimeError):
            server.bind()
        new_info = os.lstat(path)
        self.assertEqual(
            (new_info.st_dev, new_info.st_ino),
            (old_info.st_dev, old_info.st_ino),
        )

    def test_non_socket_paths_and_unsafe_parents_are_refused(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        root = Path(tmp.name)

        file_path = root / "regular.sock"
        file_path.write_text("keep", encoding="utf-8")
        server = self.module.ControlServer(
            file_path, RecordingController(True)
        )
        with self.assertRaises(RuntimeError):
            server.bind()
        self.assertEqual(
            file_path.read_text(encoding="utf-8"),
            "keep",
        )

        target = root / "target"
        target.write_text("untouched", encoding="utf-8")
        link_path = root / "link.sock"
        link_path.symlink_to(target)
        server = self.module.ControlServer(
            link_path, RecordingController(True)
        )
        with self.assertRaises(RuntimeError):
            server.bind()
        self.assertTrue(link_path.is_symlink())
        self.assertEqual(target.read_text(encoding="utf-8"), "untouched")

        not_dir = root / "not-a-dir"
        not_dir.write_text("parent", encoding="utf-8")
        nested = not_dir / "control.sock"
        server = self.module.ControlServer(
            nested, RecordingController(True)
        )
        with self.assertRaises(RuntimeError):
            server.bind()
        self.assertEqual(not_dir.read_text(encoding="utf-8"), "parent")

        bound = self.module.ControlServer(
            root / "already.sock", RecordingController(True)
        )
        bound.bind()
        self.addCleanup(bound.close)
        with self.assertRaises(RuntimeError):
            bound.bind()

    def test_unbound_server_and_abrupt_clients_do_not_break_service(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        path = Path(tmp.name) / "control.sock"
        unbound = self.module.ControlServer(
            path, RecordingController(True)
        )
        with self.assertRaises(RuntimeError):
            unbound.serve_forever()

        controller = RecordingController(True)
        _, path = self._start_server(controller)
        for _ in range(3):
            client = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            client.connect(str(path))
            client.close()
        reply = self._exchange(
            path,
            b'{"name":"reverseproxy","action":"stop"}\n',
        )
        self._assert_reply(reply, True)
        self.assertEqual(controller.calls, [("reverseproxy", "stop")])


if __name__ == "__main__":
    unittest.main()
