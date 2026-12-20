#!/usr/bin/env python3
"""Compile Ollama Modelfiles into a llama.cpp router preset INI.

The output is a llama.cpp ``--models-preset`` file with ``version = 1`` and
one ``[<id>]`` section per input model::

    version = 1

    [qwen3.5-4b]
    model = /models/LLM/qwen3.5-4b/Qwen3.5-4B-Q5_K_M.gguf
    ctx-size = 32768
    ...
    parallel = 1
    cache-ram = 0
    slot-save-path = /slots/llm

Usage
-----

Compile an explicit list of Ollama Modelfiles (or files named
``<id>.Modelfile``) and print the INI to stdout::

    python3 scripts/llm-modelfile.py --models-root data/common/models \\
        data/common/models/LLM/qwen3.5-4b/Modelfile \\
        data/common/models/LLM/bge-small-en-v1.5/Modelfile \\
        data/common/models/muse/Modelfile

Pass a directory to discover ``<id>.Modelfile`` files in it and ``Modelfile``
files in it or in subdirectories. This supports the existing layout
``data/common/models/LLM/*/Modelfile`` and ``data/common/models/muse/Modelfile``::

    python3 scripts/llm-modelfile.py --models-root data/common/models \\
        data/common/models/LLM data/common/models/muse/Modelfile

Use ``-o FILE`` to write the INI to a file (``-o -`` writes stdout). The script
only reads Modelfiles and writes the requested output path; it never edits a
live router preset, restarts a service, or deploys anything.

Input format
------------

* ``FROM <path>`` is required exactly once. Paths must be container paths
  ``/models/...`` or ``/blobs/sha256-...``. Relative paths (for example
  ``./model.gguf``) are allowed only with ``--models-root``; they are resolved
  relative to the Modelfile's directory and emitted as ``/models/<path>``.
  Path traversal (``..``, escapes from ``--models-root``, symlink escapes)
  and non-container paths are rejected.
* ``PARAMETER <name> <value>`` supports:
  ``num_ctx`` -> ``ctx-size``, ``num_gpu`` -> ``n-gpu-layers``,
  ``temperature`` -> ``temp``, ``top_p`` -> ``top-p``, ``top_k`` -> ``top-k``,
  ``repeat_penalty`` -> ``repeat-penalty``, ``min_p`` -> ``min-p``,
  ``num_predict`` -> ``n-predict``, ``num_thread`` -> ``threads``,
  ``seed`` -> ``seed``, ``repeat_last_n`` -> ``repeat-last-n``.
* A comment of the form ``# ainode: key = value`` sets an explicitly
  allowlisted llama.cpp router setting: ``runtime``, ``mmproj``, ``no-mmproj-offload``,
  ``no-mmproj``, ``cache-type-k``, ``cache-type-v``, ``fit``, ``threads``,
  ``batch-size``, ``ubatch-size``, ``embedding``, ``pooling``, ``flash-attn``,
  ``ctx-size``, ``n-gpu-layers``, ``temp``, ``top-p``, ``top-k``, ``min-p``,
  ``repeat-penalty``, ``n-predict``, ``seed``, ``repeat-last-n``.
* Every section gets managed defaults ``parallel = 1``, ``cache-ram = 0`` and
  ``slot-save-path = /slots/llm``. Overriding those through ``ainode`` comments
  is rejected.
* Unsupported directives (for example ``TEMPLATE``, ``SYSTEM``, ``ADAPTER``,
  ``LICENSE``, ``MESSAGE``), unknown parameters, malformed values, duplicate
  settings and injection attempts fail with a file:line error and exit status 1.

Only the Python standard library is used.
"""

from __future__ import annotations

import argparse
import math
import os
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path


class CompileError(Exception):
    """A Modelfile or CLI input cannot be compiled safely."""


MANAGED_DEFAULTS = (
    ("parallel", "1"),
    ("cache-ram", "0"),
    ("slot-save-path", "/slots/llm"),
)
MANAGED_KEYS = frozenset(key for key, _ in MANAGED_DEFAULTS)

ID_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._:-]{0,127}\Z")
INT_RE = re.compile(r"-?[0-9]{1,20}\Z")
FLOAT_RE = re.compile(
    r"-?(?:[0-9]{1,20}(?:\.[0-9]{0,20})?|\.[0-9]{1,20})(?:[eE][+-]?[0-9]{1,3})?\Z"
)
SEGMENT_RE = re.compile(r"[A-Za-z0-9._@+-]+\Z")
BLOB_RE = re.compile(r"/blobs/sha256-[0-9a-fA-F]{1,128}\Z")
AINODE_KEY_RE = re.compile(r"[a-z0-9][a-z0-9-]*\Z")


def _v_int(value: str) -> str:
    if not INT_RE.fullmatch(value):
        raise ValueError("expected an integer")
    return value


def _v_int_min1(value: str) -> str:
    value = _v_int(value)
    if int(value) < -1:
        raise ValueError("expected an integer >= -1")
    return value


def _v_nonneg_int(value: str) -> str:
    value = _v_int(value)
    if int(value) < 0:
        raise ValueError("expected a non-negative integer")
    return value


def _v_positive_int(value: str) -> str:
    value = _v_int(value)
    if int(value) < 1:
        raise ValueError("expected a positive integer")
    return value


def _v_float(value: str) -> str:
    if not FLOAT_RE.fullmatch(value):
        raise ValueError("expected a finite decimal number")
    number = float(value)
    if not math.isfinite(number):
        raise ValueError("expected a finite decimal number")
    return value


def _v_nonneg_float(value: str) -> str:
    value = _v_float(value)
    if float(value) < 0.0:
        raise ValueError("expected a non-negative number")
    return value


def _v_positive_float(value: str) -> str:
    value = _v_float(value)
    if float(value) <= 0.0:
        raise ValueError("expected a positive number")
    return value


def _v_unit_float(value: str) -> str:
    value = _v_float(value)
    if not 0.0 <= float(value) <= 1.0:
        raise ValueError("expected a number between 0 and 1")
    return value


def _v_bool(value: str) -> str:
    lowered = value.lower()
    if lowered not in {"true", "false"}:
        raise ValueError("expected true or false")
    return lowered


def _v_runtime(value: str) -> str:
    if value.lower() not in {"llamacpp", "prism"}:
        raise ValueError("expected llamacpp or prism")
    return value.lower()


def _v_fit(value: str) -> str:
    lowered = value.lower()
    if lowered not in {"on", "off", "true", "false"}:
        raise ValueError("expected on, off, true or false")
    return lowered


def _v_flash_attn(value: str) -> str:
    lowered = value.lower()
    if lowered not in {"true", "false", "on", "off", "auto"}:
        raise ValueError("expected true, false, on, off or auto")
    return lowered


def _v_pooling(value: str) -> str:
    lowered = value.lower()
    if lowered not in {"none", "mean", "cls", "last", "rank"}:
        raise ValueError("expected none, mean, cls, last or rank")
    return lowered


def _v_kv_type(value: str) -> str:
    lowered = value.lower()
    if lowered not in {
        "f32",
        "f16",
        "bf16",
        "q8_0",
        "q4_0",
        "q4_1",
        "q5_0",
        "q5_1",
        "iq4_nl",
    }:
        raise ValueError("expected a supported llama.cpp KV cache type")
    return lowered


PARAMETER_MAP = {
    "num_ctx": ("ctx-size", _v_positive_int),
    "num_gpu": ("n-gpu-layers", _v_int_min1),
    "temperature": ("temp", _v_nonneg_float),
    "top_p": ("top-p", _v_unit_float),
    "top_k": ("top-k", _v_nonneg_int),
    "repeat_penalty": ("repeat-penalty", _v_positive_float),
    "min_p": ("min-p", _v_unit_float),
    "num_predict": ("n-predict", _v_int_min1),
    "num_thread": ("threads", _v_positive_int),
    "seed": ("seed", _v_int),
    "repeat_last_n": ("repeat-last-n", _v_int_min1),
}

AINODE_MAP = {
    "mmproj": None,  # validated as a model path
    "runtime": _v_runtime,
    "no-mmproj-offload": _v_bool,
    "no-mmproj": _v_bool,
    "cache-type-k": _v_kv_type,
    "cache-type-v": _v_kv_type,
    "fit": _v_fit,
    "threads": _v_positive_int,
    "batch-size": _v_positive_int,
    "ubatch-size": _v_positive_int,
    "embedding": _v_bool,
    "pooling": _v_pooling,
    "flash-attn": _v_flash_attn,
    "ctx-size": _v_positive_int,
    "n-gpu-layers": _v_int_min1,
    "temp": _v_nonneg_float,
    "top-p": _v_unit_float,
    "top-k": _v_nonneg_int,
    "min-p": _v_unit_float,
    "repeat-penalty": _v_positive_float,
    "n-predict": _v_int_min1,
    "seed": _v_int,
    "repeat-last-n": _v_int_min1,
}


@dataclass
class ModelSpec:
    model_id: str
    source: Path
    model: str
    settings: list[tuple[str, str]] = field(default_factory=list)


def _error(source: Path, lineno: int, message: str) -> CompileError:
    return CompileError(f"{source}:{lineno}: {message}")


def _validate_model_path(value: str, source: Path, models_root: Path | None) -> str:
    """Validate a FROM/mmproj path and return its /models/... form."""
    if not value or len(value) > 1024:
        raise ValueError("invalid empty or overly long path")
    if any(ord(ch) < 32 or ord(ch) == 127 or ch.isspace() for ch in value):
        raise ValueError("path must not contain whitespace or control characters")
    if "\\" in value or "\x00" in value:
        raise ValueError("path must not contain backslashes or NUL bytes")
    if "//" in value or value.endswith("/"):
        raise ValueError("path contains an empty component")

    root = models_root.resolve() if models_root is not None else None

    if value.startswith("/"):
        if value.startswith("/blobs/"):
            if not BLOB_RE.fullmatch(value):
                raise ValueError("blob path must be /blobs/sha256-<hex>")
            return value
        if not value.startswith("/models/"):
            raise ValueError("absolute path must start with /models/ or /blobs/sha256-")
        rest = value[len("/models/") :]
        if not rest:
            raise ValueError("path must name a file under /models/")
        segments = rest.split("/")
        if any(
            segment in {"", ".", ".."} or not SEGMENT_RE.fullmatch(segment)
            for segment in segments
        ):
            raise ValueError("path contains a traversal or unsafe component")
        if root is not None:
            candidate = root.joinpath(*segments)
            try:
                resolved = candidate.resolve(strict=False)
                resolved.relative_to(root)
            except (OSError, ValueError) as exc:
                raise ValueError("path escapes --models-root") from exc
        return value

    if root is None:
        raise ValueError("relative path requires --models-root")

    relative = value
    while relative.startswith("./"):
        relative = relative[2:]
    if not relative or relative.startswith("/"):
        raise ValueError("invalid relative path")
    segments = relative.split("/")
    if any(
        segment in {"", ".", ".."} or not SEGMENT_RE.fullmatch(segment)
        for segment in segments
    ):
        raise ValueError("path contains a traversal or unsafe component")

    try:
        modelfile_dir = source.resolve().parent
        modelfile_dir.relative_to(root)
    except (OSError, ValueError) as exc:
        raise ValueError(
            "relative path requires the Modelfile to be under --models-root"
        ) from exc

    try:
        target = modelfile_dir.joinpath(*segments).resolve(strict=False)
        relative_target = target.relative_to(root)
    except (OSError, ValueError) as exc:
        raise ValueError("path escapes --models-root") from exc
    if not relative_target.parts:
        raise ValueError("path must name a file under /models/")
    return "/models/" + relative_target.as_posix()


def infer_model_id(source: Path) -> str:
    name = source.name
    if name == "Modelfile":
        model_id = source.parent.name
    elif name.endswith(".Modelfile") and len(name) > len(".Modelfile"):
        model_id = name[: -len(".Modelfile")]
    else:
        raise CompileError(
            f"{source}: filename must be Modelfile or <id>.Modelfile"
        )
    if not ID_RE.fullmatch(model_id) or model_id.endswith(":latest"):
        raise CompileError(f"{source}: invalid model id {model_id!r}")
    return model_id


def _add_setting(
    settings: dict[str, str],
    key: str,
    value: str,
    source: Path,
    lineno: int,
) -> None:
    if key in settings:
        raise _error(source, lineno, f"duplicate setting '{key}'")
    settings[key] = value


def parse_modelfile(
    source: Path,
    *,
    models_root: Path | None = None,
    model_id: str | None = None,
) -> ModelSpec:
    """Parse one Ollama Modelfile into a ModelSpec."""
    source = Path(source)
    if model_id is None:
        model_id = infer_model_id(source)
    elif not ID_RE.fullmatch(model_id) or model_id.endswith(":latest"):
        raise CompileError(f"{source}: invalid model id {model_id!r}")

    try:
        text = source.read_text(encoding="utf-8")
    except UnicodeDecodeError as exc:
        raise CompileError(f"{source}: not valid UTF-8") from exc
    except OSError as exc:
        raise CompileError(f"{source}: {exc.strerror or exc}") from exc
    if "\x00" in text:
        raise CompileError(f"{source}: NUL bytes are not allowed")

    model: str | None = None
    model_line = 0
    settings: dict[str, str] = {}

    for lineno, raw_line in enumerate(text.splitlines(), 1):
        line = raw_line.strip()
        if not line:
            continue

        if line.startswith("#"):
            comment = line[1:].lstrip()
            if comment[:7].lower() != "ainode:":
                continue
            rest = comment[7:].strip()
            if "=" not in rest:
                raise _error(
                    source, lineno, "malformed '# ainode: key = value' comment"
                )
            key, value = rest.split("=", 1)
            key = key.strip()
            value = value.strip()
            if not key or not value:
                raise _error(
                    source, lineno, "malformed '# ainode: key = value' comment"
                )
            if not AINODE_KEY_RE.fullmatch(key):
                raise _error(source, lineno, f"invalid ainode setting name {key!r}")
            if key in MANAGED_KEYS:
                raise _error(
                    source,
                    lineno,
                    f"managed setting '{key}' cannot be overridden",
                )
            if key not in AINODE_MAP:
                raise _error(source, lineno, f"unsupported ainode setting '{key}'")
            validator = AINODE_MAP[key]
            try:
                if validator is None:
                    validated = _validate_model_path(value, source, models_root)
                else:
                    validated = validator(value)
            except ValueError as exc:
                raise _error(
                    source, lineno, f"invalid value for '{key}': {exc}"
                ) from exc
            _add_setting(settings, key, validated, source, lineno)
            continue

        parts = line.split()
        directive = parts[0].upper()
        if directive == "FROM":
            if len(parts) != 2:
                raise _error(source, lineno, "FROM expects exactly one path")
            if model is not None:
                raise _error(
                    source, lineno, f"duplicate FROM (first at line {model_line})"
                )
            try:
                model = _validate_model_path(parts[1], source, models_root)
            except ValueError as exc:
                raise _error(source, lineno, f"invalid FROM path: {exc}") from exc
            model_line = lineno
        elif directive == "PARAMETER":
            if len(parts) != 3:
                raise _error(source, lineno, "PARAMETER expects a name and one value")
            parameter = parts[1]
            if parameter not in PARAMETER_MAP:
                raise _error(
                    source, lineno, f"unsupported PARAMETER '{parameter}'"
                )
            key, validator = PARAMETER_MAP[parameter]
            try:
                value = validator(parts[2])
            except ValueError as exc:
                raise _error(
                    source,
                    lineno,
                    f"invalid value for PARAMETER {parameter}: {exc}",
                ) from exc
            _add_setting(settings, key, value, source, lineno)
        else:
            raise _error(source, lineno, f"unsupported directive '{parts[0]}'")

    if model is None:
        raise CompileError(f"{source}: missing FROM directive")

    return ModelSpec(
        model_id=model_id,
        source=source,
        model=model,
        settings=list(settings.items()),
    )


def discover_modelfiles(paths: list[str | Path]) -> list[Path]:
    """Expand files and directories into a de-duplicated list of Modelfiles."""
    found: list[Path] = []
    seen: set[Path] = set()

    def add(path: Path) -> None:
        key = path.resolve()
        if key not in seen:
            seen.add(key)
            found.append(path)

    for raw in paths:
        path = Path(raw)
        if path.is_file():
            add(path)
        elif path.is_dir():
            for dirpath, dirnames, filenames in os.walk(path):
                dirnames.sort()
                filenames.sort()
                directory = Path(dirpath)
                for filename in filenames:
                    if filename == "Modelfile" or filename.endswith(".Modelfile"):
                        add(directory / filename)
        elif path.exists():
            raise CompileError(f"{path}: not a regular file or directory")
        else:
            raise CompileError(f"{path}: no such file or directory")

    if not found:
        raise CompileError("no Modelfiles found in the given paths")
    return found


def render_specs(specs: list[ModelSpec]) -> str:
    """Render ModelSpecs as a deterministic llama.cpp router INI."""
    lines = ["version = 1"]
    for spec in sorted(specs, key=lambda item: item.model_id):
        lines.append("")
        lines.append(f"[{spec.model_id}]")
        lines.append(f"model = {spec.model}")
        for key, value in spec.settings:
            lines.append(f"{key} = {value}")
        for key, value in MANAGED_DEFAULTS:
            lines.append(f"{key} = {value}")
    return "\n".join(lines) + "\n"


def _build(
    paths: list[str | Path],
    models_root: Path | None = None,
) -> tuple[str, list[Path]]:
    root = Path(models_root) if models_root is not None else None
    if root is not None and not root.is_dir():
        raise CompileError(f"--models-root is not a directory: {root}")

    files = discover_modelfiles(paths)
    specs: list[ModelSpec] = []
    by_id: dict[str, Path] = {}
    for source in files:
        model_id = infer_model_id(source)
        if model_id in by_id:
            raise CompileError(
                f"{source}: duplicate model id '{model_id}' "
                f"(already defined by {by_id[model_id]})"
            )
        by_id[model_id] = source
        specs.append(parse_modelfile(source, models_root=root, model_id=model_id))
    return render_specs(specs), files


def compile_paths(
    paths: list[str | Path],
    models_root: Path | None = None,
) -> str:
    """Compile Modelfile paths/directories into a router INI string."""
    text, _ = _build(paths, models_root)
    return text


def _write_output(text: str, output: str, inputs: list[Path]) -> None:
    if output in {"-", ""}:
        sys.stdout.write(text)
        return
    target = Path(output)
    try:
        target_resolved = target.resolve(strict=False)
        for source in inputs:
            if target_resolved == source.resolve():
                raise CompileError(
                    f"refusing to overwrite input Modelfile: {target}"
                )
        if target.exists() and target.is_dir():
            raise CompileError(f"output path is a directory: {target}")
        parent = target.parent
        if not parent.exists() or not parent.is_dir():
            raise CompileError(f"output directory does not exist: {parent}")
        temp = target.with_name(f".{target.name}.tmp.{os.getpid()}")
        try:
            temp.write_text(text, encoding="utf-8")
            os.replace(temp, target)
        except OSError:
            try:
                temp.unlink()
            except OSError:
                pass
            raise
    except CompileError:
        raise
    except OSError as exc:
        raise CompileError(f"cannot write {target}: {exc.strerror or exc}") from exc


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="llm-modelfile.py",
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument(
        "--models-root",
        type=Path,
        default=None,
        metavar="DIR",
        help=(
            "host directory mounted at /models; required for relative FROM and "
            "mmproj paths and used to reject jail escapes"
        ),
    )
    parser.add_argument(
        "-o",
        "--output",
        default="-",
        metavar="FILE",
        help="write the generated router INI to FILE instead of stdout ('-' = stdout)",
    )
    parser.add_argument(
        "paths",
        nargs="+",
        metavar="PATH",
        help=(
            "Modelfile or <id>.Modelfile file, or directory to scan for "
            "Modelfile and <id>.Modelfile files"
        ),
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        text, inputs = _build(args.paths, args.models_root)
        _write_output(text, args.output, inputs)
    except CompileError as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
