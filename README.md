# AINode Local

Run AI privately on your own Linux PC and use it from a browser on your home network. **Open WebUI** brings local chat, document search, image generation and speech together. You can also use each service directly from another app or agent.

You choose the services and models. With local models, your prompts and files stay on your machine. Web search sends queries to search engines, page extraction visits the URLs you supply, and any cloud provider you connect receives the requests you send it. Keep AINode on a trusted network: not every API requires a password.

Based on [AINode ROCm](https://github.com/legal-hkr/ainode-rocm). This fork adds optional services and a Memory Manager that lets several AI tools share one GPU.

## Choose what to run

Only the nginx reverse proxy always starts. Set `COMPOSE_PROFILES` in `.env` to a comma-separated list. Start small; you can add services later.

| Profile | What it adds |
|---|---|
| `openwebui` | Chat in your browser, with Chroma for document search |
| `ollama` | Run local models from Ollama's library or import your own GGUF files |
| `llm,memory-manager` | Run GGUFs and Bonsai through one model server, switch models automatically and manage GPU use from a dashboard |
| `prism` or `strata` | Standalone Bonsai server or Strata for larger mixture-of-experts models |
| `comfyui` | Generate images and video using visual workflows |
| `kokoro` | Read replies aloud using local text-to-speech |
| `searxng,crawl4ai` | Search the web and turn pages into readable text; either works independently |
| `hindsight,hindsight-decider` | Optional [long-term agent memory](docs/setup.md#memory-hindsight-and-its-decider-both-cpu-only) |

## Install

For a new installation, use Linux, Git, Docker with Buildx and Compose 2.24.4+, OpenSSL and `gettext` (for `envsubst`). Run Docker as your regular user. Local LLMs use Vulkan by default on AMD; ComfyUI uses ROCm. Search and page extraction need no GPU. [Upgrading an existing stack?](UPGRADING.md)

### 1. Prepare the folders and settings

```bash
git clone https://github.com/Lunchtimeme/ainode-local.git ainode
cd ainode
mkdir -p data/{chroma,openwebui/data,ollama,comfyui/user,comfyui/custom_nodes}
mkdir -p data/common/models/{LLM,bonsai,strata,checkpoints,loras,vae}
mkdir -p data/{searxng,crawl4ai,hindsight,decider,strata,reverseproxy/htpasswd,reverseproxy/sites-enabled} ssl
cp examples/searxng/settings.yml data/searxng/
cp examples/crawl4ai/config.yml data/crawl4ai/
scripts/init-env.sh
```

Open `.env` in a text editor. The script generates private keys and tokens; don't share this file. Set `AINODE_USER_UID` to the output of `id -u`. For GPU access, set the render and video group IDs as shown in the comments. Check `AINODE_GPU_ARCH` if using ComfyUI. Set `DEFAULT_USER_ROLE=pending` so later signups do not get admin access.

Replace the default search and page extraction profiles with your own. For example, for chat, images and web search:

```ini
COMPOSE_PROFILES=openwebui,ollama,comfyui,searxng
```

**Sharing one GPU?** Use `openwebui,llm,memory-manager,comfyui,searxng` instead. Set `COMPOSE_FILE=compose.yml:compose.memory.yml`, run `scripts/init-memory-manager.sh` and [configure your models and VRAM budgets](docs/memory-manager.md) before starting. Replace the sample model ID and path in `data/llm/models.ini` and its matching budget in `data/memory-manager/config.json` with your own. Use `llm` **instead of** the standalone `ollama` and `prism` profiles. The manager can save chat context in RAM while ComfyUI uses the GPU.

### 2. Set up browser access

Put `ainode.crt` and `ainode.key` in `ssl/`. The [certificate guide](examples/ssl/README.md) includes a single command for a self-signed certificate. If you enabled ComfyUI, run `scripts/set-basic-auth.sh --user comfyui` to choose a password. For Hindsight, repeat with `--user hindsight`.

Point the names you use at the AINode PC in your router's DNS. For access on the PC itself, you can instead add this line to `/etc/hosts`:

```text
127.0.0.1 openwebui.localdomain comfyui.localdomain ollama.localdomain bonsai.localdomain searxng.localdomain crawl4ai.localdomain
```

On another device, use the PC's LAN IP instead of `127.0.0.1`. Use the hostnames in your browser, not the bare IP: nginx uses the name to select the service.

### 3. Build and start

From the `ainode` folder, run these commands for a **new installation**:

```bash
scripts/render-config.sh   # Generate nginx routes for your selection
scripts/build-base.sh      # Build the shared Python image for UI and GPU services
docker compose build       # Build the selected services
docker compose up -d       # Pull remaining images and start in the background
docker compose ps          # Check what's running
```

The first build can download many gigabytes. [Setup details and disk estimates](docs/setup.md) cover smaller installations and adding services later.

## Add your own models

- **Ollama:** Choose a tag from the [model library](https://ollama.com/library) and run `docker compose exec ollama ollama pull MODEL:TAG`, replacing `MODEL:TAG` with your choice. Or put a GGUF and its `Modelfile` in `data/common/models/LLM/my-model/`. Use `FROM /models/LLM/my-model/your-file.gguf` in the Modelfile, then run `docker compose exec ollama ollama create my-model -f /models/LLM/my-model/Modelfile`.
- **Managed LLM:** The same folder appears as `/models/LLM/my-model/`. Open the [dashboard](http://127.0.0.1:8787/) on the host, sign in with `data/memory-manager/manager.key` and use **Enroll LLM** to add more models using [Ollama-style Modelfiles](docs/memory-manager.md). Other apps on the host can use `http://127.0.0.1:19874/v1`.
- **ComfyUI:** Put checkpoints in `data/common/models/checkpoints/`, LoRAs in `loras/` and VAEs in `vae/` under the same models folder. Open **[ComfyUI](https://comfyui.localdomain)**, sign in and test a workflow with your chosen checkpoint.

## Make Open WebUI your hub

Open **[Open WebUI](https://openwebui.localdomain)** and create the first administrator account. Set `ENABLE_SIGNUP=false` in `.env` and run `docker compose up -d --no-deps openwebui` to apply it. Check the signup setting in the admin panel too, since saved settings can override the environment.

In **Admin Panel → Settings**, configure the services you enabled. These are **Docker addresses**, not browser links. Inside Open WebUI, `localhost` means the WebUI container itself.

| Settings | What to enter |
|---|---|
| Connections → Ollama | Normally connected automatically. Check `http://ainode-ollama:11434` or, for managed models, `http://ainode-memory-manager:11434`. |
| Connections → OpenAI-compatible | For standalone Prism use `http://ainode-prism:8080/v1`. For the managed server use `http://ainode-memory-manager:8080/v1` as an alternative to the Ollama connection. |
| Images → ComfyUI | Use `http://ainode-comfyui:8188` or `http://ainode-memory-manager:8188` when managed. Export your working ComfyUI workflow in **API format**, import it here and map the prompt and other inputs. |
| Web Search → SearXNG | Enable search and set the query URL to `http://ainode-searxng:8080/search`. |
| Audio → Text-to-Speech | Choose the OpenAI-compatible engine and set the Kokoro base URL to `http://ainode-kokoro-fastapi:8880/v1`. |

Save, start a new chat and select your model. Attach a document, enable web search or try image generation from the chat. For models that call tools, you can also import the [native image tool](examples/openwebui/tools/native_image_gen_v2.py) under **Workspace → Tools**. Enable its `managed_mode` setting when using the Memory Manager.

[Full setup guide](docs/setup.md) · [Memory Manager](docs/memory-manager.md) · [Linux tray](desktop/tray/) · [Agent integrations](AGENTS.md)
