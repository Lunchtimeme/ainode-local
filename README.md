# AINode Local

Run AI locally and privately on your Linux PC. AINode’s **[Memory Manager](docs/memory-manager.md)** lets multiple language models and image generators share one GPU. They stay loaded together when they fit in video memory (VRAM) and take turns when they don’t.

**Open WebUI** brings chat, documents, images and speech together in your browser. You can also **supercharge a cloud-hosted agent** with local web search, page reading and long-term memory without replacing its cloud model.

You choose the services and models. With local models, your prompts and files stay on your machine. Web search sends queries to search engines, page extraction visits the URLs you supply, and any cloud provider you connect receives the requests you send it. Keep AINode on a trusted network: not every API requires a password.

Based on [AINode ROCm](https://github.com/legal-hkr/ainode-rocm).

## How the Memory Manager shares VRAM

Suppose your chat model asks ComfyUI for an image. If there isn’t room for both, the manager can save the chat model’s context in system RAM, unload it and let ComfyUI use the GPU. The next chat request brings the model back. A web search or other ordinary tool call won’t evict it.

**Route every model and image request through the manager.** It checks each job’s configured peak against free VRAM and a safety margin, and refuses jobs that still won’t fit after unloading idle models. Accurate budgets matter: it can’t limit programs that bypass it.

## Choose what to run

Only the nginx reverse proxy always starts. Set `COMPOSE_PROFILES` in `.env` to a comma-separated list. Start small; you can add services later.

| Profile | What it adds |
|---|---|
| `llm,memory-manager` | **Default:** one server for GGUF and Bonsai models, with automatic switching and a VRAM dashboard |
| `ollama` | Standalone alternative for Ollama’s model library and native CLI |
| `prism` | Only needed for a separate, standalone Bonsai server |
| `strata` | Run larger mixture-of-experts models alongside the managed server |
| `openwebui` | Chat in your browser, with Chroma for document search |
| `comfyui` | Generate images and video using visual workflows |
| `kokoro` | Read replies aloud using local text-to-speech |
| `searxng,crawl4ai` | Search the web and turn pages into readable text; either works independently |
| `hindsight` | [Long-term agent memory](docs/setup.md#memory-hindsight-and-its-decider-both-cpu-only); optionally add `hindsight-decider` |

Example `COMPOSE_PROFILES` settings:

- **Local chat (default):** `openwebui,llm,memory-manager`
- **Chat, images and web search:** `openwebui,llm,memory-manager,comfyui,searxng`
- **Standalone Ollama chat:** `openwebui,ollama`
- **Tools for a cloud agent:** `searxng,crawl4ai,hindsight`. SearXNG finds pages, Crawl4AI turns them into Markdown and Hindsight remembers facts between sessions. Set `AINODE_HINDSIGHT_LLM_*` for an existing local or hosted extraction model, then [connect your agent](AGENTS.md). A hosted extractor receives the text it processes.

## Install

For a new installation, use Linux, Git, Docker with Buildx and Compose 2.24.4+, OpenSSL and `gettext` (for `envsubst`). Run Docker as your regular user. Local LLMs use Vulkan by default on AMD; ComfyUI uses ROCm. Search and page extraction need no GPU. [Upgrading an existing stack?](UPGRADING.md)

### 1. Prepare the folders and settings

```bash
git clone https://github.com/Lunchtimeme/ainode-local.git ainode
cd ainode
mkdir -p data/{chroma,openwebui/data,ollama/models/blobs,comfyui/user,comfyui/custom_nodes}
mkdir -p data/common/models/{LLM,bonsai,strata,checkpoints,loras,vae}
mkdir -p data/{searxng,crawl4ai,hindsight,decider,strata,reverseproxy/htpasswd,reverseproxy/sites-enabled} ssl
cp examples/searxng/settings.yml data/searxng/
cp examples/crawl4ai/config.yml data/crawl4ai/
scripts/init-env.sh
```

Open `.env` in a text editor. The script generates private keys and tokens; don't share this file. Set `AINODE_USER_UID` to the output of `id -u`. For GPU access, set the render and video group IDs as shown in the comments. Check `AINODE_GPU_ARCH` if using ComfyUI. Set `DEFAULT_USER_ROLE=pending` so later signups do not get admin access.

Set `COMPOSE_PROFILES` to your selection above. **Without the Memory Manager**, comment out `COMPOSE_FILE` in `.env` and skip the next step. Don’t combine standalone `ollama` or `prism` with the managed server.

**When using the Memory Manager**, keep `COMPOSE_FILE=compose.yml:compose.memory.yml` and run `scripts/init-memory-manager.sh`. This creates example settings, not model downloads. Before starting:

1. Put your chosen GGUF in `data/common/models/LLM/my-model/`. In `data/llm/models.ini`, replace the example section name with `[my-model]` and set `model = /models/LLM/my-model/your-file.gguf`.
2. In `data/memory-manager/config.json`, use the same ID (`my-model`) in `model` and `models`, set [peak VRAM budgets](docs/memory-manager.md) in MiB and remove unused backends. Keep `comfyui` if you enabled image generation.

### 2. Set up browser access

Put `ainode.crt` and `ainode.key` in `ssl/`. The [certificate guide](examples/ssl/README.md) includes a single command for a self-signed certificate. If you enabled ComfyUI, run `scripts/set-basic-auth.sh --user comfyui` to choose a password. For Hindsight, repeat with `--user hindsight`.

Point the names you use at the AINode PC in your router's DNS. For access on the PC itself, you can instead add this line to `/etc/hosts`:

```text
127.0.0.1 openwebui.localdomain comfyui.localdomain ollama.localdomain bonsai.localdomain searxng.localdomain crawl4ai.localdomain hindsight.localdomain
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

- **Managed LLM:** Open the [dashboard](http://127.0.0.1:8787/) on the host, sign in with `data/memory-manager/manager.key` and use **Enroll LLM** to add more models using [Ollama-style Modelfiles](docs/memory-manager.md). Other apps on the host can use `http://127.0.0.1:19874/v1`.
- **Ollama:** Choose a tag from the [model library](https://ollama.com/library) and run `docker compose exec ollama ollama pull MODEL:TAG`, replacing `MODEL:TAG` with your choice. Or put a GGUF and its `Modelfile` in `data/common/models/LLM/my-model/`. Use `FROM /models/LLM/my-model/your-file.gguf` in the Modelfile, then run `docker compose exec ollama ollama create my-model -f /models/LLM/my-model/Modelfile`.
- **ComfyUI:** Put checkpoints in `data/common/models/checkpoints/`, LoRAs in `loras/` and VAEs in `vae/` under the same models folder. Open **[ComfyUI](https://comfyui.localdomain)**, sign in and test a workflow with your chosen checkpoint.

## Make Open WebUI your hub

Open **[Open WebUI](https://openwebui.localdomain)** and create the first administrator account. Set `ENABLE_SIGNUP=false` in `.env` and run `docker compose up -d --no-deps openwebui` to apply it. Check the signup setting in the admin panel too, since saved settings can override the environment.

In **Admin Panel → Settings**, configure the services you enabled. These are **Docker addresses**, not browser links. Inside Open WebUI, `localhost` means the WebUI container itself.

| Settings | What to enter |
|---|---|
| Connections → Ollama | The default `http://ainode-memory-manager:11434` speaks the Ollama API without a separate Ollama install. For standalone Ollama use `http://ainode-ollama:11434`. |
| Connections → OpenAI-compatible | Use `http://ainode-memory-manager:8080/v1` instead of the Ollama connection if preferred. Standalone Prism: `http://ainode-prism:8080/v1`. |
| Images → ComfyUI | Use `http://ainode-memory-manager:8188` (only use `http://ainode-comfyui:8188` without the manager). Export your working ComfyUI workflow in **API format**, import it here and map the prompt and other inputs. |
| Web Search → SearXNG | Enable search and set the query URL to `http://ainode-searxng:8080/search`. |
| Audio → Text-to-Speech | Choose the OpenAI-compatible engine and set the Kokoro base URL to `http://ainode-kokoro-fastapi:8880/v1`. |

Save, start a new chat and select your model. Attach a document, enable web search or try image generation from the chat. For models that call tools, you can also import the [native image tool](examples/openwebui/tools/native_image_gen_v2.py) under **Workspace → Tools**. Enable its `managed_mode` setting when using the Memory Manager.

## Optional desktop tray

On KDE Plasma or another desktop with a StatusNotifierItem tray, the icon shows VRAM pressure and lets you release the GPU or open the dashboard. **Skip this on headless systems or desktops without tray support.** The stack and Memory Manager work without it.

After installing the [tray build dependencies](desktop/tray/#build), run from the repository root as your desktop user:

```bash
make -C desktop/tray && install -Dm755 desktop/tray/ainode-tray ~/.local/bin/ainode-tray
AINODE_MANAGER_KEY_FILE="$PWD/data/memory-manager/manager.key" ~/.local/bin/ainode-tray &
```

[Full setup guide](docs/setup.md) · [Memory Manager](docs/memory-manager.md) · [Linux tray](desktop/tray/) · [Agent integrations](AGENTS.md)
