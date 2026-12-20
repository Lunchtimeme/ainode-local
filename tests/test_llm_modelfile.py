"""Tests for scripts/llm-modelfile.py.

Stdlib only. All compilations use temporary directories or read the checked-in
example Modelfiles; no live preset, container or service is touched.
"""

import importlib.util
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parents[1]
SCRIPT_PATH = REPO_ROOT / "scripts" / "llm-modelfile.py"
MANAGED = {
    "parallel": "1",
    "cache-ram": "0",
    "slot-save-path": "/slots/llm",
}


def _load_module():
    name = "llm_modelfile_under_test"
    spec = importlib.util.spec_from_file_location(name, SCRIPT_PATH)
    if spec is None or spec.loader is None:
        raise AssertionError("cannot load scripts/llm-modelfile.py")
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    try:
        spec.loader.exec_module(module)
    finally:
        sys.modules.pop(name, None)
    return module


def parse_router_ini(text):
    """Parse the top-level version/section layout used by llama.cpp presets."""
    version = None
    sections = {}
    current = None
    for lineno, raw in enumerate(text.splitlines(), 1):
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("["):
            if not line.endswith("]"):
                raise AssertionError(f"bad section line {lineno}: {raw!r}")
            current = line[1:-1]
            if not current or current in sections:
                raise AssertionError(f"bad/duplicate section {current!r}")
            sections[current] = {}
            continue
        if "=" not in line:
            raise AssertionError(f"bad line {lineno}: {raw!r}")
        key, value = (part.strip() for part in line.split("=", 1))
        if current is None:
            if key != "version" or version is not None:
                raise AssertionError(f"bad top-level key {key!r}")
            version = value
        else:
            if key in sections[current]:
                raise AssertionError(f"duplicate {current}.{key}")
            sections[current][key] = value
    if version != "1":
        raise AssertionError(f"missing version = 1, got {version!r}")
    return sections


class ModelfileCompilerTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.mod = _load_module()

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.root = Path(self._tmp.name) / "models"
        self.root.mkdir()
        self.addCleanup(self._tmp.cleanup)

    def write(self, relative, content):
        path = self.root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        return path

    def compile_files(self, *paths, models_root=None):
        args = [str(path) for path in paths]
        root = self.root if models_root is None else models_root
        return parse_router_ini(self.mod.compile_paths(args, models_root=root))

    def assert_compile_error(self, content, needle=None, *, name="bad.Modelfile"):
        path = self.write(name, content)
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(path)], models_root=self.root)
        message = str(caught.exception)
        if needle is not None:
            self.assertIn(needle, message)
        return message

    # --- checked-in inputs and discovery ---------------------------------

    def example_files(self):
        qwen = REPO_ROOT / "examples/ollama/qwen3.5-4b-hindsight.Modelfile"
        muse = REPO_ROOT / "examples/memory-manager/muse.Modelfile"
        return [
            self.write("LLM/qwen3.5-4b/Modelfile", qwen.read_text()),
            self.write("LLM/bge-small-en-v1.5/Modelfile",
                       "FROM ./bge-small-en-v1.5-f16.gguf\nPARAMETER num_gpu 0\n"
                       "PARAMETER num_ctx 512\nPARAMETER temperature 0\n"),
            self.write("muse/Modelfile", muse.read_text()),
        ]

    def test_checked_in_modelfiles_compile(self):
        output = self.mod.compile_paths(
            self.example_files(),
            models_root=self.root,
        )
        sections = parse_router_ini(output)
        self.assertEqual(
            set(sections), {"qwen3.5-4b", "bge-small-en-v1.5", "muse"}
        )

        qwen = sections["qwen3.5-4b"]
        self.assertEqual(
            qwen["model"],
            "/models/LLM/qwen3.5-4b/Qwen3.5-4B-Q5_K_M.gguf",
        )
        self.assertEqual(qwen["ctx-size"], "32768")
        self.assertEqual(qwen["n-predict"], "-1")
        self.assertEqual(qwen["temp"], "0.0")
        self.assertEqual(qwen["top-p"], "1.0")
        self.assertEqual(qwen["top-k"], "20")
        self.assertEqual(qwen["min-p"], "0.0")
        self.assertEqual(qwen["repeat-penalty"], "1.0")

        bge = sections["bge-small-en-v1.5"]
        self.assertEqual(
            bge["model"],
            "/models/LLM/bge-small-en-v1.5/bge-small-en-v1.5-f16.gguf",
        )
        self.assertEqual(bge["n-gpu-layers"], "0")
        self.assertEqual(bge["ctx-size"], "512")
        self.assertEqual(bge["temp"], "0")

        muse = sections["muse"]
        self.assertEqual(
            muse["model"],
            "/models/muse/Muse-Glimmer-1.5-30B-Uncensored-IQ3_S.gguf",
        )
        self.assertEqual(muse["ctx-size"], "196608")

        for model_id, values in sections.items():
            for key, value in MANAGED.items():
                self.assertEqual(values.get(key), value, (model_id, key))

    def test_discovery_by_existing_directories(self):
        self.example_files()
        self.write("muse/Modelfile.dedicated", "invalid")
        llm_dir = self.root / "LLM"
        muse_dir = self.root / "muse"
        output = self.mod.compile_paths(
            [llm_dir, muse_dir], models_root=self.root
        )
        sections = parse_router_ini(output)
        self.assertEqual(
            set(sections), {"qwen3.5-4b", "bge-small-en-v1.5", "muse"}
        )
        # Modelfile.dedicated is not Modelfile and must not be compiled.
        self.assertNotIn("Modelfile.dedicated", output)

    def test_directory_of_id_modelfiles_and_nested_modelfile(self):
        self.write("models/alpha.Modelfile", "FROM /models/a.gguf\n")
        self.write("models/beta.Modelfile", "FROM /models/b.gguf\n")
        self.write("models/nested/gamma/Modelfile", "FROM /models/c.gguf\n")
        # Unrelated names are ignored during directory discovery.
        self.write("models/notes.txt", "ignore me\n")
        self.write("models/Modelfile.dedicated", "ignore me too\n")
        sections = parse_router_ini(
            self.mod.compile_paths([self.root / "models"], models_root=self.root)
        )
        self.assertEqual(set(sections), {"alpha", "beta", "gamma"})
        self.assertEqual(sections["alpha"]["model"], "/models/a.gguf")
        self.assertEqual(sections["gamma"]["model"], "/models/c.gguf")

    def test_output_is_sorted_and_deterministic(self):
        self.write("z.Modelfile", "FROM /models/z.gguf\n")
        self.write("a.Modelfile", "FROM /models/a.gguf\n")
        first = self.mod.compile_paths(
            [self.root / "z.Modelfile", self.root / "a.Modelfile"],
            models_root=self.root,
        )
        second = self.mod.compile_paths(
            [self.root / "a.Modelfile", self.root / "z.Modelfile"],
            models_root=self.root,
        )
        self.assertEqual(first, second)
        self.assertLess(first.index("[a]"), first.index("[z]"))

    def test_explicit_file_requires_known_filename(self):
        path = self.write("not-a-modelfile.txt", "FROM /models/a.gguf\n")
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(path)], models_root=self.root)
        self.assertIn("Modelfile", str(caught.exception))

    def test_duplicate_ids_rejected(self):
        self.write("dup.Modelfile", "FROM /models/a.gguf\n")
        self.write("dup/Modelfile", "FROM /models/b.gguf\n")
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([self.root], models_root=self.root)
        self.assertIn("duplicate model id", str(caught.exception))

    def test_invalid_id_rejected(self):
        for name in ("bad id.Modelfile", "bad].Modelfile", ".hidden.Modelfile"):
            with self.subTest(name=name):
                path = self.write(name, "FROM /models/a.gguf\n")
                with self.assertRaises(self.mod.CompileError) as caught:
                    self.mod.compile_paths([str(path)], models_root=self.root)
                self.assertIn("invalid model id", str(caught.exception))

    def test_no_modelfiles_found(self):
        empty = self.root / "empty"
        empty.mkdir()
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(empty)], models_root=self.root)
        self.assertIn("no Modelfiles found", str(caught.exception))

    # --- directives and parameter mapping --------------------------------

    def test_parameters_map_to_llama_cpp_keys(self):
        path = self.write(
            "p.Modelfile",
            "\n".join(
                [
                    "# regular comment",
                    "FROM /models/p.gguf",
                    "PARAMETER num_ctx 8192",
                    "PARAMETER num_gpu 99",
                    "PARAMETER temperature 0.7",
                    "PARAMETER top_p 0.9",
                    "PARAMETER top_k 40",
                    "PARAMETER repeat_penalty 1.1",
                    "PARAMETER min_p 0.05",
                    "PARAMETER num_predict -1",
                    "PARAMETER num_thread 8",
                    "PARAMETER seed 42",
                    "PARAMETER repeat_last_n 64",
                    "",
                ]
            ),
        )
        section = self.compile_files(path)["p"]
        expected = {
            "model": "/models/p.gguf",
            "ctx-size": "8192",
            "n-gpu-layers": "99",
            "temp": "0.7",
            "top-p": "0.9",
            "top-k": "40",
            "repeat-penalty": "1.1",
            "min-p": "0.05",
            "n-predict": "-1",
            "threads": "8",
            "seed": "42",
            "repeat-last-n": "64",
            **MANAGED,
        }
        self.assertEqual(section, expected)

    def test_binary_blob_from_path_allowed(self):
        blob = "/blobs/sha256-" + "0123456789abcdef" * 4
        path = self.write("blob.Modelfile", f"FROM {blob}\n")
        section = self.compile_files(path)["blob"]
        self.assertEqual(section["model"], blob)
        for key, value in MANAGED.items():
            self.assertEqual(section[key], value)

    def test_ainode_allowlisted_comments(self):
        path = self.write(
            "vision.Modelfile",
            "\n".join(
                [
                    "FROM /models/vision.gguf",
                    "# ainode: runtime = prism",
                    "# ainode: mmproj = /models/mmproj.gguf",
                    "# ainode: no-mmproj-offload = true",
                    "# ainode: cache-type-k = q8_0",
                    "# ainode: cache-type-v = q4_0",
                    "# ainode: fit = off",
                    "# ainode: threads = 16",
                    "# ainode: batch-size = 256",
                    "# ainode: ubatch-size = 128",
                    "# ainode: embedding = false",
                    "# ainode: pooling = last",
                    "# ainode: flash-attn = true",
                    "# ainode: no-mmproj = false",
                    "# unrelated comment is ignored",
                    "",
                ]
            ),
        )
        section = self.compile_files(path)["vision"]
        self.assertEqual(section["runtime"], "prism")
        self.assertEqual(section["mmproj"], "/models/mmproj.gguf")
        self.assertEqual(section["no-mmproj-offload"], "true")
        self.assertEqual(section["cache-type-k"], "q8_0")
        self.assertEqual(section["cache-type-v"], "q4_0")
        self.assertEqual(section["fit"], "off")
        self.assertEqual(section["threads"], "16")
        self.assertEqual(section["batch-size"], "256")
        self.assertEqual(section["ubatch-size"], "128")
        self.assertEqual(section["embedding"], "false")
        self.assertEqual(section["pooling"], "last")
        self.assertEqual(section["flash-attn"], "true")
        self.assertEqual(section["no-mmproj"], "false")

    def test_ainode_flexible_comment_spacing(self):
        path = self.write(
            "spaced.Modelfile",
            "FROM /models/s.gguf\n#ainode:threads=4\n#  ainode: cache-type-k = f16\n",
        )
        section = self.compile_files(path)["spaced"]
        self.assertEqual(section["threads"], "4")
        self.assertEqual(section["cache-type-k"], "f16")

    def test_relative_from_and_mmproj_with_models_root(self):
        self.write("muse/model.gguf", "placeholder")
        self.write("muse/proj.gguf", "placeholder")
        path = self.write(
            "muse/Modelfile",
            "FROM ./model.gguf\n# ainode: mmproj = ./proj.gguf\n",
        )
        section = self.compile_files(path)["muse"]
        self.assertEqual(section["model"], "/models/muse/model.gguf")
        self.assertEqual(section["mmproj"], "/models/muse/proj.gguf")

    def test_relative_without_dot_slash_and_direct_models_root(self):
        self.write("sub/model.gguf", "x")
        path = self.write("sub/Modelfile", "FROM model.gguf\n")
        section = self.compile_files(path)["sub"]
        self.assertEqual(section["model"], "/models/sub/model.gguf")

        # A models root pointing directly at the model directory also works.
        section = self.compile_files(
            path, models_root=self.root / "sub"
        )["sub"]
        self.assertEqual(section["model"], "/models/model.gguf")

    def test_relative_mmproj_without_dot_slash(self):
        self.write("muse/proj.gguf", "x")
        path = self.write(
            "muse/Modelfile",
            "FROM /models/muse/model.gguf\n# ainode: mmproj = proj.gguf\n",
        )
        section = self.compile_files(path)["muse"]
        self.assertEqual(section["mmproj"], "/models/muse/proj.gguf")

    # --- rejected directives, parameters, and values ---------------------

    def test_unsupported_directives_rejected(self):
        cases = {
            "SYSTEM you are helpful": "SYSTEM",
            "TEMPLATE {{ .Prompt }}": "TEMPLATE",
            "ADAPTER /models/adapter.bin": "ADAPTER",
            "LICENSE MIT": "LICENSE",
            "MESSAGE user hello": "MESSAGE",
            "RENDERER some-renderer": "RENDERER",
            "PARAMETERX num_ctx 10": "PARAMETERX",
            "parallel = 8": "parallel",
        }
        for line, name in cases.items():
            with self.subTest(line=line):
                self.assert_compile_error(
                    f"FROM /models/x.gguf\n{line}\n",
                    f"unsupported directive '{name}'",
                )

    def test_unsupported_parameters_rejected(self):
        for parameter in ("stop", "mirostat", "foo", "num_parallel"):
            with self.subTest(parameter=parameter):
                self.assert_compile_error(
                    f"FROM /models/x.gguf\nPARAMETER {parameter} 1\n",
                    f"unsupported PARAMETER '{parameter}'",
                )

    def test_missing_and_malformed_from(self):
        self.assert_compile_error("PARAMETER num_ctx 1024\n", "missing FROM")
        self.assert_compile_error(
            "FROM /models/a.gguf\nFROM /models/b.gguf\n", "duplicate FROM"
        )
        self.assert_compile_error("FROM\n", "FROM expects exactly one path")
        self.assert_compile_error(
            "FROM /models/a.gguf extra\n", "FROM expects exactly one path"
        )

    def test_parameter_syntax_and_duplicates_rejected(self):
        self.assert_compile_error(
            "FROM /models/a.gguf\nPARAMETER num_ctx\n", "PARAMETER expects"
        )
        self.assert_compile_error(
            "FROM /models/a.gguf\nPARAMETER num_ctx 1 2\n", "PARAMETER expects"
        )
        self.assert_compile_error(
            "FROM /models/a.gguf\nPARAMETER num_ctx 1\nPARAMETER num_ctx 2\n",
            "duplicate setting 'ctx-size'",
        )
        self.assert_compile_error(
            "FROM /models/a.gguf\nPARAMETER num_ctx 1\n"
            "# ainode: ctx-size = 2\n",
            "duplicate setting 'ctx-size'",
        )
        self.assert_compile_error(
            "FROM /models/a.gguf\nPARAMETER num_thread 2\n"
            "# ainode: threads = 4\n",
            "duplicate setting 'threads'",
        )

    def test_managed_defaults_cannot_be_overridden(self):
        for key, value in (
            ("parallel", "2"),
            ("cache-ram", "4096"),
            ("slot-save-path", "/tmp/slots"),
        ):
            with self.subTest(key=key):
                self.assert_compile_error(
                    f"FROM /models/a.gguf\n# ainode: {key} = {value}\n",
                    f"managed setting '{key}' cannot be overridden",
                )

    def test_invalid_parameter_values_rejected(self):
        cases = [
            "PARAMETER temperature nan",
            "PARAMETER temperature inf",
            "PARAMETER temperature 0x10",
            "PARAMETER temperature -0.1",
            "PARAMETER top_p 1.5",
            "PARAMETER top_p -0.1",
            "PARAMETER min_p 2",
            "PARAMETER top_k 1.5",
            "PARAMETER top_k -1",
            "PARAMETER num_ctx 0",
            "PARAMETER num_ctx -1",
            "PARAMETER num_gpu -2",
            "PARAMETER num_predict -2",
            "PARAMETER repeat_penalty 0",
            "PARAMETER num_thread 0",
        ]
        for line in cases:
            with self.subTest(line=line):
                self.assert_compile_error(
                    f"FROM /models/a.gguf\n{line}\n",
                    "invalid value",
                )

    def test_invalid_ainode_comments_rejected(self):
        cases = [
            ("# ainode: mmproj\n", "malformed"),
            ("# ainode: threads =\n", "malformed"),
            ("# ainode: = 4\n", "malformed"),
            ("# ainode: Temp = 0.5\n", "invalid ainode setting name"),
            ("# ainode: unknown-key = 1\n", "unsupported ainode setting"),
            ("# ainode: threads = 0\n", "invalid value"),
            ("# ainode: batch-size = 1.5\n", "invalid value"),
            ("# ainode: ubatch-size = -1\n", "invalid value"),
            ("# ainode: embedding = yes\n", "invalid value"),
            ("# ainode: no-mmproj-offload = 1\n", "invalid value"),
            ("# ainode: pooling = average\n", "invalid value"),
            ("# ainode: fit = maybe\n", "invalid value"),
            ("# ainode: cache-type-k = q3_k\n", "invalid value"),
            ("# ainode: threads = 4 extra\n", "invalid value"),
            ("# ainode: threads = 4#5\n", "invalid value"),
        ]
        for line, needle in cases:
            with self.subTest(line=line):
                self.assert_compile_error(
                    f"FROM /models/a.gguf\n{line}\n", needle
                )

    # --- path traversal and injection ------------------------------------

    def test_relative_from_requires_models_root(self):
        path = self.write("m.Modelfile", "FROM ./model.gguf\n")
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(path)], models_root=None)
        self.assertIn("requires --models-root", str(caught.exception))

    def test_path_traversal_and_non_container_paths_rejected(self):
        cases = [
            "/etc/passwd",
            "/models/../etc/passwd",
            "/models/foo/../../secret.gguf",
            "/models/./foo.gguf",
            "/models//foo.gguf",
            "/models/foo/",
            "/models/",
            "/models/foo;rm",
            "/models/foo bar.gguf",
            "/blobs/sha256-",
            "/blobs/sha256-../secret",
            "/blobs/sha256-nothex",
            "/blobs/other",
            "../secret.gguf",
            "../../secret.gguf",
            "./../secret.gguf",
            "sub/../../secret.gguf",
            "./link/../../secret.gguf",
            "foo\\..\\bar.gguf",
            "~/model.gguf",
            "\x01bad",
        ]
        for value in cases:
            with self.subTest(value=value):
                path = self.write("bad.Modelfile", f"FROM {value}\n")
                with self.assertRaises(self.mod.CompileError):
                    self.mod.compile_paths([str(path)], models_root=self.root)

    def test_relative_from_symlink_escape_rejected(self):
        outside = Path(self._tmp.name) / "outside"
        outside.mkdir()
        (outside / "secret.gguf").write_bytes(b"secret")
        (self.root / "link").symlink_to(outside, target_is_directory=True)
        (self.root / "escape").mkdir()
        (self.root / "escape" / "link").symlink_to(
            outside, target_is_directory=True
        )

        for from_value in ("./link/secret.gguf", "/models/link/secret.gguf"):
            with self.subTest(from_value=from_value):
                path = self.write(
                    "escape/Modelfile", f"FROM {from_value}\n"
                )
                with self.assertRaises(self.mod.CompileError) as caught:
                    self.mod.compile_paths([str(path)], models_root=self.root)
                self.assertIn("escapes --models-root", str(caught.exception))

    def test_relative_modelfile_outside_models_root_rejected(self):
        outside = Path(self._tmp.name) / "outside"
        outside.mkdir()
        (outside / "model.gguf").write_bytes(b"x")
        path = outside / "Modelfile"
        path.write_text("FROM ./model.gguf\n", encoding="utf-8")
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(path)], models_root=self.root)
        self.assertIn("under --models-root", str(caught.exception))

    def test_mmproj_path_traversal_rejected(self):
        path = self.write(
            "m.Modelfile",
            "FROM /models/m.gguf\n# ainode: mmproj = /models/../secret.gguf\n",
        )
        with self.assertRaises(self.mod.CompileError):
            self.mod.compile_paths([str(path)], models_root=self.root)

    def test_mmproj_relative_requires_models_root(self):
        path = self.write(
            "m.Modelfile",
            "FROM /models/m.gguf\n# ainode: mmproj = ./proj.gguf\n",
        )
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(path)], models_root=None)
        self.assertIn("requires --models-root", str(caught.exception))

    def test_nul_byte_and_injection_lines_rejected(self):
        path = self.root / "nul.Modelfile"
        path.write_bytes(b"FROM /models/a.gguf\nPARAMETER num_ctx 1\x00\n")
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(path)], models_root=self.root)
        self.assertIn("NUL", str(caught.exception))

        self.assert_compile_error(
            "FROM /models/a.gguf\nparallel = 99\n", "unsupported directive"
        )
        self.assert_compile_error(
            "FROM /models/a.gguf\nPARAMETER temperature 0.5\nSYSTEM hi\n",
            "unsupported directive 'SYSTEM'",
        )

    def test_invalid_utf8_rejected(self):
        path = self.root / "badutf8.Modelfile"
        path.write_bytes(b"FROM /models/a.gguf\n# \xff\n")
        with self.assertRaises(self.mod.CompileError) as caught:
            self.mod.compile_paths([str(path)], models_root=self.root)
        self.assertIn("UTF-8", str(caught.exception))

    # --- CLI behavior ----------------------------------------------------

    def run_cli(self, *args, cwd=None):
        return subprocess.run(
            [sys.executable, str(SCRIPT_PATH), *map(str, args)],
            cwd=str(cwd) if cwd is not None else None,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            check=False,
        )

    def test_cli_stdout_and_output_file(self):
        self.write("cli/demo.Modelfile", "FROM /models/demo.gguf\n")
        source = self.root / "cli" / "demo.Modelfile"
        result = self.run_cli("--models-root", self.root, source)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue(result.stdout.startswith("version = 1\n"))
        self.assertEqual(result.stderr, "")
        sections = parse_router_ini(result.stdout)
        self.assertEqual(sections["demo"]["model"], "/models/demo.gguf")
        expected = result.stdout

        out = Path(self._tmp.name) / "out.ini"
        result = self.run_cli(
            "--models-root", self.root, "-o", out, self.root / "cli"
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "")
        self.assertEqual(out.read_text(encoding="utf-8"), expected)

    def test_cli_errors_are_nonzero_and_do_not_write_output(self):
        bad = self.write("bad.Modelfile", "FROM ../secret.gguf\n")
        out = Path(self._tmp.name) / "should-not-exist.ini"
        result = self.run_cli(
            "--models-root", self.root, "-o", out, bad
        )
        self.assertEqual(result.returncode, 1)
        self.assertTrue(result.stderr.startswith("error: "))
        self.assertFalse(out.exists())

        result = self.run_cli(
            "--models-root", self.root, "missing-path"
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn("no such file or directory", result.stderr)

        not_dir = self.write("notdir", "x")
        result = self.run_cli("--models-root", not_dir, bad)
        self.assertEqual(result.returncode, 1)
        self.assertIn("not a directory", result.stderr)

    def test_cli_refuses_to_overwrite_input_modelfile(self):
        source = self.write("keep.Modelfile", "FROM /models/a.gguf\n")
        original = source.read_text(encoding="utf-8")
        result = self.run_cli(
            "--models-root", self.root, "-o", source, source
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn("refusing to overwrite", result.stderr)
        self.assertEqual(source.read_text(encoding="utf-8"), original)

    def test_cli_help_documents_usage(self):
        result = self.run_cli("--help")
        self.assertEqual(result.returncode, 0)
        for needle in (
            "--models-root",
            "--output",
            "llama.cpp",
            "Modelfile",
            "parallel = 1",
            "cache-ram = 0",
            "slot-save-path = /slots/llm",
        ):
            self.assertIn(needle, result.stdout)


if __name__ == "__main__":
    unittest.main()
