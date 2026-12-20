"""Isolated regression tests for native_image_gen_v2.py managed mode.

Stdlib only: external modules (aiohttp, fastapi, pydantic, open_webui) are
stubbed in sys.modules only while the tool module is loaded, and all network,
database, and sleep calls are replaced with in-memory fakes.
"""

import asyncio
import importlib.util
import json
import sys
import types
import unittest
from contextlib import ExitStack
from pathlib import Path
from unittest import mock


TOOL_PATH = (
    Path(__file__).resolve().parents[1]
    / "examples"
    / "openwebui"
    / "tools"
    / "native_image_gen_v2.py"
)


class _StubField:
    def __init__(self, default=None, description=None, **kwargs):
        self.default = default
        self.description = description
        self.kwargs = kwargs


def _stub_field(default=None, description=None, **kwargs):
    return _StubField(default=default, description=description, **kwargs)


class _StubBaseModel:
    def __init__(self, **overrides):
        values = {}
        for cls in reversed(type(self).__mro__):
            for name in getattr(cls, "__annotations__", {}):
                raw = cls.__dict__.get(name)
                if isinstance(raw, _StubField):
                    values[name] = raw.default
                elif raw is not None:
                    values[name] = raw
        values.update(overrides)
        for name, value in values.items():
            setattr(self, name, value)


def _module(name, **attrs):
    module = types.ModuleType(name)
    module.__path__ = []
    for key, value in attrs.items():
        setattr(module, key, value)
    return module


class _NoNetwork:
    def __init__(self, *args, **kwargs):
        raise AssertionError("unexpected real network client construction")


async def _unexpected_async(*args, **kwargs):
    raise AssertionError("Open WebUI dependency was not replaced by a fake")


def _load_tool():
    class Request:
        pass

    class GenerateImageForm:
        def __init__(self, *args, **kwargs):
            self.args = args
            self.kwargs = kwargs

    class Users:
        @staticmethod
        async def get_user_by_id(*args, **kwargs):
            await _unexpected_async()

    class Chats:
        @staticmethod
        async def add_message_files_by_id_and_message_id(*args, **kwargs):
            await _unexpected_async()

    def is_saved_chat_id(chat_id):
        return False

    aiohttp = _module(
        "aiohttp",
        ClientSession=_NoNetwork,
        ClientTimeout=_NoNetwork,
    )
    fastapi = _module("fastapi", Request=Request)
    pydantic = _module(
        "pydantic",
        BaseModel=_StubBaseModel,
        Field=_stub_field,
    )
    images = _module(
        "open_webui.routers.images",
        image_generations=_unexpected_async,
        GenerateImageForm=GenerateImageForm,
    )
    routers = _module("open_webui.routers", images=images)
    users_mod = _module("open_webui.models.users", Users=Users)
    chats_mod = _module("open_webui.models.chats", Chats=Chats)
    models = _module(
        "open_webui.models",
        users=users_mod,
        chats=chats_mod,
    )
    chat_id_mod = _module("open_webui.utils.chat_id", is_saved_chat_id=is_saved_chat_id)
    utils = _module("open_webui.utils", chat_id=chat_id_mod)
    open_webui = _module(
        "open_webui",
        routers=routers,
        models=models,
        utils=utils,
    )

    stubs = {
        "aiohttp": aiohttp,
        "fastapi": fastapi,
        "pydantic": pydantic,
        "open_webui": open_webui,
        "open_webui.routers": routers,
        "open_webui.routers.images": images,
        "open_webui.models": models,
        "open_webui.models.users": users_mod,
        "open_webui.models.chats": chats_mod,
        "open_webui.utils": utils,
        "open_webui.utils.chat_id": chat_id_mod,
    }
    module_name = "native_image_gen_v2_under_test"
    saved = {name: sys.modules.get(name) for name in stubs}
    try:
        sys.modules.update(stubs)
        spec = importlib.util.spec_from_file_location(module_name, TOOL_PATH)
        assert spec is not None and spec.loader is not None
        module = importlib.util.module_from_spec(spec)
        sys.modules[module_name] = module
        spec.loader.exec_module(module)
        return module
    finally:
        sys.modules.pop(module_name, None)
        for name, previous in saved.items():
            if previous is None:
                sys.modules.pop(name, None)
            else:
                sys.modules[name] = previous


class _AsyncioProxy:
    def __init__(self, real, sleep):
        self._real = real
        self.sleep = sleep

    def __getattr__(self, name):
        return getattr(self._real, name)


class ManagedImageTest(unittest.IsolatedAsyncioTestCase):
    @classmethod
    def setUpClass(cls):
        cls.tool = _load_tool()

    def test_managed_mode_valve_defaults_off_with_description(self):
        valves = self.tool.Tools.Valves()
        self.assertIs(valves.managed_mode, False)

        description = self.tool.Tools.Valves.managed_mode.description.lower()
        for needle in (
            "memory manager",
            "proxied comfyui",
            "unload",
            "save",
            "restore",
            "free",
            "sleep",
            "error",
        ):
            self.assertIn(needle, description)

        # Existing opt-in switching defaults stay untouched.
        self.assertIs(valves.unload_ollama_models, True)
        self.assertIs(valves.unload_llamacpp_models, True)
        self.assertIs(valves.free_comfyui_after_generation, True)
        self.assertEqual(valves.llamacpp_url, "http://ainode-prism:8080")

    async def _run_generate(self, *, managed, fail_generation):
        switching = []
        sleeps = []
        events = []
        generation_calls = []
        persisted = []
        image_url = "/api/v1/files/1/content"
        images = [{"url": image_url}]
        saved_slots = {"bonsai25-27b": "bonsai25-27b.slot"}

        async def fake_emit(event):
            events.append(event)

        async def fake_sleep(seconds):
            sleeps.append(seconds)
            return None

        async def fake_unload_ollama(*, api_url):
            switching.append(("unload_ollama", api_url))
            return True

        async def fake_save_slots(*, api_url):
            switching.append(("save_llamacpp_slots", api_url))
            return dict(saved_slots)

        async def fake_unload_llamacpp(*, api_url):
            switching.append(("unload_llamacpp", api_url))
            return 1

        async def fake_restore_slots(saved, *, api_url):
            switching.append(("restore_llamacpp_slots", api_url, dict(saved)))
            return len(saved)

        async def fake_free_comfyui(*, api_url, wait_timeout=10.0):
            switching.append(("free_comfyui", api_url))
            return True

        async def fake_image_generations(*, request, form_data, user):
            generation_calls.append((form_data.prompt, form_data.model))
            if fail_generation:
                raise RuntimeError("generation failed")
            return images

        async def fake_add_message_files(chat_id, message_id, files):
            persisted.append((chat_id, message_id, list(files)))
            return list(files)

        class FakeGenerateImageForm:
            def __init__(self, prompt, model=None):
                self.prompt = prompt
                self.model = model

        class FakeChats:
            add_message_files_by_id_and_message_id = staticmethod(
                fake_add_message_files
            )

        tool = self.tool
        tools = tool.Tools()
        tools.valves.managed_mode = managed

        with ExitStack() as stack:
            def patch_attr(obj, name, value):
                stack.enter_context(mock.patch.object(obj, name, value))

            patch_attr(
                tool,
                "asyncio",
                _AsyncioProxy(asyncio, fake_sleep),
            )
            patch_attr(tool, "unload_all_models_async", fake_unload_ollama)
            patch_attr(tool, "save_llamacpp_slots_async", fake_save_slots)
            patch_attr(
                tool,
                "unload_all_llamacpp_models_async",
                fake_unload_llamacpp,
            )
            patch_attr(tool, "restore_llamacpp_slots_async", fake_restore_slots)
            patch_attr(tool, "free_comfyui_memory_async", fake_free_comfyui)
            patch_attr(tool, "image_generations", fake_image_generations)
            patch_attr(tool, "GenerateImageForm", FakeGenerateImageForm)
            patch_attr(tool, "Chats", FakeChats)
            patch_attr(
                tool,
                "is_saved_chat_id",
                lambda chat_id: chat_id == "chat-1",
            )

            result = await tools.generate_image(
                prompt="a test image",
                model="test-model",
                __request__=None,
                __user__=None,
                __event_emitter__=fake_emit,
                __chat_id__="chat-1",
                __message_id__="msg-1",
            )

        descriptions = [
            event.get("data", {}).get("description", "")
            for event in events
            if event.get("type") == "status"
        ]
        return {
            "result": json.loads(result),
            "switching": switching,
            "sleeps": sleeps,
            "events": events,
            "descriptions": descriptions,
            "generation_calls": generation_calls,
            "persisted": persisted,
            "images": images,
            "image_files": [{"type": "image", "url": image_url}],
        }

    def _assert_no_switching_statuses(self, descriptions):
        forbidden = (
            "unloading llm",
            "saving bonsai2",
            "releasing comfyui",
            "restoring bonsai2",
        )
        for description in descriptions:
            for needle in forbidden:
                self.assertNotIn(needle, description.lower())

    async def test_unmanaged_success_performs_all_switching(self):
        run = await self._run_generate(managed=False, fail_generation=False)

        self.assertEqual(
            run["switching"],
            [
                ("unload_ollama", "http://ainode-ollama:11434"),
                ("save_llamacpp_slots", "http://ainode-prism:8080"),
                ("unload_llamacpp", "http://ainode-prism:8080"),
                ("free_comfyui", "http://ainode-comfyui:8188"),
                (
                    "restore_llamacpp_slots",
                    "http://ainode-prism:8080",
                    {"bonsai25-27b": "bonsai25-27b.slot"},
                ),
            ],
        )
        self.assertEqual(run["sleeps"], [2.5, 2.5])
        self.assertEqual(run["generation_calls"], [("a test image", "test-model")])
        self.assertEqual(
            run["persisted"],
            [("chat-1", "msg-1", run["image_files"])],
        )
        self.assertEqual(run["result"]["status"], "success")
        self.assertEqual(run["result"]["images_generated"], 1)
        self.assertIn("Image generation complete.", run["descriptions"])
        self.assertIn("Releasing ComfyUI VRAM...", run["descriptions"])
        self.assertIn(
            "Restoring Bonsai2 context from RAM...",
            run["descriptions"],
        )
        chat_files_events = [
            event
            for event in run["events"]
            if event.get("type") == "chat:message:files"
        ]
        self.assertEqual(len(chat_files_events), 1)

    async def test_managed_success_skips_switching_and_sleeps(self):
        run = await self._run_generate(managed=True, fail_generation=False)

        self.assertEqual(run["switching"], [])
        self.assertEqual(run["sleeps"], [])
        self.assertEqual(run["generation_calls"], [("a test image", "test-model")])
        self.assertEqual(run["persisted"], [("chat-1", "msg-1", run["image_files"])])
        self.assertEqual(run["result"]["status"], "success")
        self.assertEqual(run["result"]["images_generated"], 1)
        self.assertIn("Generating image in ComfyUI...", run["descriptions"])
        self.assertIn("Image generation complete.", run["descriptions"])
        self._assert_no_switching_statuses(run["descriptions"])

    async def test_unmanaged_error_still_frees_and_restores(self):
        run = await self._run_generate(managed=False, fail_generation=True)

        self.assertEqual(
            run["switching"],
            [
                ("unload_ollama", "http://ainode-ollama:11434"),
                ("save_llamacpp_slots", "http://ainode-prism:8080"),
                ("unload_llamacpp", "http://ainode-prism:8080"),
                ("free_comfyui", "http://ainode-comfyui:8188"),
                (
                    "restore_llamacpp_slots",
                    "http://ainode-prism:8080",
                    {"bonsai25-27b": "bonsai25-27b.slot"},
                ),
            ],
        )
        self.assertEqual(run["sleeps"], [2.5, 2.5])
        self.assertEqual(run["persisted"], [])
        self.assertEqual(run["result"]["status"], "error")
        self.assertEqual(run["result"]["error"], "generation failed")
        self.assertIn(
            "Image generation failed: generation failed",
            run["descriptions"],
        )

    async def test_managed_error_skips_switching_and_sleeps(self):
        run = await self._run_generate(managed=True, fail_generation=True)

        self.assertEqual(run["switching"], [])
        self.assertEqual(run["sleeps"], [])
        self.assertEqual(run["persisted"], [])
        self.assertEqual(run["result"]["status"], "error")
        self.assertEqual(run["result"]["error"], "generation failed")
        self.assertIn(
            "Image generation failed: generation failed",
            run["descriptions"],
        )
        self._assert_no_switching_statuses(run["descriptions"])


if __name__ == "__main__":
    unittest.main()
