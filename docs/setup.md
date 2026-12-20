# ainode-local

> **What this is**
> A local AI stack in Docker Compose: one nginx proxy in front of services you opt into — local models, a chat UI, image generation, text-to-speech, web search, page extraction and agent memory. Nothing is installed until you name it in `COMPOSE_PROFILES`, and the proxy is the only container that always runs. Search, extraction and memory are CPU-only containers that run on any Linux box; only the GPU services care what card you have.
>
> **Where it comes from**
> A fork of [legal-hkr/ainode-rocm](https://github.com/legal-hkr/ainode-rocm), which hard-codes RDNA3 (RX 7900 XTX, `gfx1100`). This fork selects the ComfyUI PyTorch ROCm wheel for whatever `AINODE_GPU_ARCH` names — `gfx1201` by default, `gfx1100`, `gfx1030` and others work the same way — and adds SearXNG, Crawl4AI, Hindsight with its CPU decider, a per-service profile split (including separate `ollama` and `prism` profiles), shared LLM image backends, and explicit pins for every upstream ref (`AINODE_COMFYUI_REF` and friends). ComfyUI is built and tested on ROCm (RDNA4, RX 9070 XT); Ollama and Prism build from `docker/llm` with Vulkan by default, optional ROCm, or experimental CUDA. The CPU services run anywhere Docker does.

## Description

A self-hosted stack for local models, generated images, web search, page extraction and agent memory: one nginx reverse proxy in front, every service a profile you opt into. ComfyUI remains ROCm-only (RDNA4, selectable through `AINODE_GPU_ARCH`, pinned to v0.49.0). Standalone Ollama and Prism profiles build from `docker/llm/Dockerfile` and default to Vulkan, with optional ROCm and experimental CUDA; the Memory Manager's preferred managed `llm` profile uses the same image and runtimes under one supervisor. The CPU services run anywhere Docker does.

## Highlights

A privacy-focused approach is implemented as follows:

*   Telemetry across all components is disabled.
*   Two services persist by design: Open WebUI keeps generated text and images in `data/openwebui/data`, and Hindsight keeps its memory bank in `data/hindsight`.
*   The amnesic approach utilizes `tmpfs` for mounting input, output, and cache directories. This configuration necessitates periodic container restarts to prevent excessive RAM consumption.
*   Every host-specific value lives in `.env`, and optional services are Docker Compose *profiles*: an installation only builds and runs what it asks for.

## Sharing one GPU

The optional [Memory Manager](memory-manager.md) gives one GPU to a single managed **`llm`** model server (the preferred managed profile, replacing the old managed `ollama`, `prism` and `muse` services), plus Strata and ComfyUI. Standalone `ollama` and `prism` profiles remain opt-in for unmanaged use without the overlay. The `llm` service is one supervisor running `llama.cpp` or the PrismML fork per preset (`AINODE_LLM_RUNTIME=llamacpp|prism`) with `AINODE_LLM_BACKEND=vulkan` default, experimental `cuda`, or `rocm` (Prism only). It keeps a chat model warm across tool calls, makes room for a competing image job, and can park a router slot in bounded RAM. A local dashboard and [static Linux tray](../desktop/tray/) show the GPU budget and provide manual controls. Managed LLM endpoints include the OpenAI-compatible `:8080/v1` alias and the `:11434` Ollama-compatible subset (not full Ollama); model presets live in the private `data/llm/models.ini` registry. This is an opt-in preview: configure measured peaks and enable the overlay, not just the profile.

## Supercharging a hosted agent

If you already pay for a cloud agent — Claude Code, Codex, Hermes, or anything else that can call HTTP — you can keep its model and give it the three things a subscription sells separately: web search, page extraction, and memory across sessions. Install this stack with only that in mind:

```ini
COMPOSE_PROFILES=searxng,crawl4ai,hindsight,hindsight-decider
```

That is a metasearch API with no key and no quota, a headless browser that turns a URL into Markdown, and a memory service the agent writes to and reads from, all behind one reverse proxy on `*.localdomain`. The search index, the browser and the memory database are yours, and the stack calls no model vendor on its own — the fact extractor is local by default and `.env` is the only thing that can point it elsewhere; what your agent then puts into its cloud context is still up to the agent. It is also a small install: search and extraction are 8.6 GB of images with no GPU and no model, the two memory services add 6 GB, and every service here is opt-in. Memory needs an extraction model too — the stack imports a 4B one from [examples/ollama/](../examples/ollama/) (3.1 GB) or points `.env` at the ternary Bonsai 2.5 27B. Point the agent at [AGENTS.md](../AGENTS.md) and it has the endpoints, the auth and the request shapes — including the one switch the decider needs (`AINODE_HINDSIGHT_DECISION_PROVIDER=hindsight`), without which it runs but is never called.

## Components

Each component is a Docker Compose profile; the proxy is the only service that always runs. Configuration is provided for:

*   **Open WebUI (profile `openwebui`):** A versatile web interface for interacting with various AI models, local or hosted. Brings its vector store with it.
*   **Ollama (profile `ollama`):** A standalone, unmanaged backend for Large Language Models (LLMs), providing a simple and efficient way to run and manage models. Built from the shared `docker/llm/Dockerfile` with `AINODE_LLM_BACKEND=vulkan` by default, `rocm` optional, or experimental `cuda`.
*   **Bonsai 2.5 / Prism (profile `prism`):** A ternary 27B model served by the PrismML llama.cpp fork in its own `ainode-prism` container on port `8080`, independent of Ollama and standalone/unmanaged. Built from the same shared `docker/llm/Dockerfile` with the same `AINODE_LLM_BACKEND` switch. Only active when the weights are installed; setup is in [AGENTS.md](../AGENTS.md).
*   **Managed LLM (profile `llm`, Memory Manager overlay only):** One supervised llama.cpp router replacing the old managed `ollama`, `prism` and `muse` services. It selects `AINODE_LLM_RUNTIME=llamacpp` (default) or `prism` per preset from the private registry `data/llm/models.ini`, serves OpenAI-compatible requests on the manager's `:8080/v1` and `:11434` aliases plus host loopback `AINODE_LLM_PORT`, and offers only a subset of native Ollama `/api/*` compatibility. See [docs/memory-manager.md](memory-manager.md).
*   **ComfyUI (optional profile):** A node-based UI for Stable Diffusion, allowing for complex workflows and customization. Stays ROCm-only and pinned to v0.49.0; see [docs/comfyui-updates.md](comfyui-updates.md).
*   **ChromaDB (profile `openwebui`):** A vector database for storing and retrieving embeddings, enabling efficient retrieval-augmented generation (RAG). Open WebUI is its only consumer, so it is part of that profile rather than a service you enable by itself.
*   **Kokoro FastAPI (optional profile):** A backend for Text-to-Speech (TTS), providing high-quality voice generation.
*   **SearXNG (optional profile):** A metasearch engine that aggregates results from multiple search engines, used as a web search backend for Open WebUI.
*   **Crawl4AI (optional profile):** A self-hosted web extraction API for agents, exposed at `crawl4ai.localdomain`.
*   **Strata (optional profile):** An alternative local model server with OpenAI- and Anthropic-compatible endpoints. Off by default; enable with the `strata` profile.
*   **Hindsight (optional profile):** An agent memory service (retain / recall / reflect) backed by an embedded PostgreSQL. CPU only, so it needs no GPU; the LLM that extracts facts is chosen entirely from `.env` and defaults to Qwen3.5-4B on Ollama, imported once from `examples/ollama/`. Exposed at `hindsight.localdomain` behind HTTP basic auth and its own API key, so the bank can stay LAN-reachable.
*   **Hindsight decider (optional, `hindsight-decider` profile):** A 0.8B model that answers typed yes/no, choice and score questions about a memory in one forward pass, replacing a share of the memory service's LLM calls. CPU only, internal network only, off by default.
*   **Nginx:** A reverse proxy server, managing incoming requests and routing them to the appropriate backend services.

## Repository Structure

The repository is organized as follows:

*   `docker` - Contains Dockerfiles for all stack components, including the shared `docker/llm/Dockerfile` used by standalone Ollama, standalone Prism and the managed `llm` supervisor (`AINODE_LLM_BACKEND`, `AINODE_LLM_RUNTIME`).
*   `docker/llamacpp` - Startup script and router preset for the standalone Bonsai 2.5 server (`start.sh`, `models.ini`). The PrismML runtime is downloaded and checksum-pinned at image build time by `docker/llm/Dockerfile`; only the GGUF weights are user-provided, under `data/common/models/bonsai/`.
*   `scripts` - Host-side helpers: `render-config.sh` (nginx vhosts), `set-basic-auth.sh` (basic auth users), `build-base.sh` (base image with your UID), `check-compose.sh` (regression test), and `llm-modelfile.py` (compiles Ollama Modelfiles into the managed `llm` router preset).
*   `examples` - Versioned templates. `examples/reverseproxy/*` are the *source* of the generated vhosts; `examples/searxng/` and `examples/crawl4ai/` hold the runtime config files you copy into `data/`; `examples/ollama/` holds importable Modelfiles.
*   `docs` - Longer-form notes that would drown the README: [docs/hindsight-memory-cost.md](hindsight-memory-cost.md), [docs/memory-manager.md](memory-manager.md) and [docs/comfyui-updates.md](comfyui-updates.md).
*   `compose.memory.yml` - Opt-in Memory Manager overlay; the preferred managed model server is the `llm` profile. Its private preset registry lives at `data/llm/models.ini` (gitignored, seeded by `scripts/init-memory-manager.sh`).
*   `tests` - Golden configuration for `scripts/check-compose.sh`.
*   `AGENTS.md` - Service access details and conventions for agents, including the hookup for each agent-facing service.
*   `llms.txt` - A one-page map for an agent that has just discovered the repository.
*   `UPGRADING.md` - How to update an existing installation without losing data.
*   `compose.yml` - Docker Compose configuration; every host-specific value comes from `.env`.
*   `.env.example` - Documented list of every variable, with the defaults.

## Prerequisites

*   Linux (tested on Arch/CachyOS) with the `amdgpu` kernel driver. ComfyUI requires AMD ROCm; its userspace lives inside the image, so a system ROCm install is not required. Standalone Ollama and Prism default to Vulkan (Mesa Vulkan drivers are included in their images), with optional ROCm and experimental CUDA builds; the managed `llm` backend uses the same choices (`rocm` is Prism-only for `llm`).
*   **Docker Engine with Compose 2.20 or newer** (`docker compose version`). 2.20 is the first release with `depends_on: required: false`, which the optional services rely on.
*   **BuildKit**, i.e. the `docker buildx` plugin (`docker buildx version`). The Dockerfiles use cache mounts so repeated builds do not re-download packages. On Arch: `sudo pacman -S docker-buildx`.
*   **gettext**, which provides `envsubst` (`command -v envsubst`). `scripts/render-config.sh` needs it. On Arch: `sudo pacman -S gettext`; Debian/Ubuntu: `gettext-base`; Fedora: `gettext`.
*   **git**, `curl`, and `openssl`.
*   Disk: **3 GB** for the proxy alone, **12 GB** for a search-and-extract sidecar; Ollama and Prism are now separate images built from the shared `docker/llm/Dockerfile`, so you build and download only the profiles and backend you use (the old single 16 GB Ollama+Prism image is gone). ComfyUI is still the largest image at ~24 GB. Model weights are separate, live in `data/`, and are your choice (a 4B GGUF is 3.1 GB, a ternary 27B 7.2 GB, a diffusion model 5-12 GB). Some images are built locally, so plan for the build cache too.
*   Your user in the `docker` group (so the compose commands work without sudo).

Podman is **not** supported: the helper scripts call `docker exec` by default. If you want to experiment, set `AINODE_DOCKER=podman`, but expect rough edges.

## Getting Started

### Before you start

The first build is the expensive part, and it is a download. Per service, measured on a reference install:

| Profile | Services | Built or pulled | Image size |
|---|---|---|---|
| *(always)* | `reverseproxy` | built | 0.6 GB, plus a 2.5 GB base image built once |
| `ollama` | `ollama` | built (`docker/llm`) | 690 MB Vulkan (552 MB shared base) |
| `prism` | `prism` | built (`docker/llm`) | 683 MB Vulkan (552 MB shared base) |
| `openwebui` | `openwebui` + `chroma` | built | 21 GB + 2.6 GB |
| `searxng` | `searxng` | pulled | 0.4 GB |
| `crawl4ai` | `crawl4ai` | pulled | 8.2 GB |
| `hindsight` | `hindsight` | pulled | 4.1 GB (1.1 GB download) |
| `hindsight-decider` | `hindsight-decider` | built | 1.7 GB + 1.5 GiB of weights on first start |
| `comfyui` | `comfyui` | built | 24 GB (`~13 GB` downloaded) |
| `kokoro` | `kokoro-fastapi` | built | 7.3 GB |
| `strata` | `strata` | pulled | ~3 GB, plus the model |

Sizes are the image on disk, measured on a reference install; weights are not in them. Ollama and Prism used to share one 16 GB image; they are now built separately from the shared `docker/llm/Dockerfile` with the backend you select (`vulkan` by default), so only the profiles you enable are downloaded. The preferred managed `llm` profile builds from the same shared image targets; standalone `ollama` and `prism` remain unmanaged opt-ins. ComfyUI remains a ROCm-only build, pinned to v0.49.0. What that means per use case:

| You want | `COMPOSE_PROFILES` | Images | Weights |
|---|---|---|---|
| an agent that can search and read pages | `searxng,crawl4ai` | 12 GB | none |
| …and memory across sessions | `searxng,crawl4ai,hindsight,hindsight-decider` | 18 GB | 3.1 GB extractor + 1.5 GiB decider |
| a chat UI against a hosted model | `openwebui` | 27 GB | none |
| the full local stack | `ollama,prism,openwebui,searxng,crawl4ai,hindsight` | images above (Ollama and Prism separate) | whatever you download |

That is why `.env.example` starts with only `searxng,crawl4ai`: it reaches a working sidecar in one pull, and every GPU-heavy service is one line away.

1.  **Clone the repository:**
    ```bash
    git clone https://github.com/Lunchtimeme/ainode-local.git ainode
    cd ainode
    ```

2.  **Create the data directory structure:**
    ```bash
    mkdir -p data/{chroma,comfyui/user,comfyui/custom_nodes,common/models/{bonsai,strata},crawl4ai,decider,desktop/home,desktop/home_i3,hindsight,ollama,openwebui/data,reverseproxy/htpasswd,reverseproxy/sites-enabled,searxng,strata} ssl
    ```
    `sites-enabled` is spelled with a hyphen: `compose.yml` mounts exactly that path, and anything else leaves nginx with no server blocks at all.

3.  **Seed the runtime configuration files.** These two files are mounted by path, so they must exist *before* the containers start:
    ```bash
    cp examples/searxng/settings.yml data/searxng/settings.yml
    cp examples/crawl4ai/config.yml  data/crawl4ai/config.yml
    ```
    * SearXNG needs `settings.yml` for its engine list and for the JSON API that Open WebUI and agents use. Without it SearXNG generates a default file that serves HTML only.
    * Crawl4AI mounts `config.yml` as a *file*. If it is missing, Docker creates an empty **directory** in its place and the service will not start.

    `scripts/render-config.sh` checks both and tells you if one is missing.

4.  **Place SSL certificates:**
    Copy `ainode.crt` and `ainode.key` into the `ssl` directory; the reverse proxy uses them for HTTPS. Two ways to get them are in [examples/ssl/README.md](../examples/ssl/README.md): a one-command self-signed certificate for trying things out, or a local CA you install once so every browser trusts the stack. Either way **the certificate must list every hostname you use** - the SAN list in `examples/ssl/ainode.conf` matches the vhosts. The `ssl` directory is gitignored so your keys never leave your machine.

5.  **Create Basic Auth credentials** (for each basic-auth service you enable: `comfyui`, `hindsight`):
    ```bash
    scripts/set-basic-auth.sh --user comfyui
    scripts/set-basic-auth.sh --user hindsight
    ```
    Each prompts for a password and updates that user in `data/reverseproxy/htpasswd/.htpasswd`, leaving the other entries alone. The hash must not live in `.env`: `$apr1$...` contains `$`, which compose reads as variable interpolation and silently strips.

6.  **Configure the installation:**
    ```bash
    scripts/init-env.sh
    $EDITOR .env
    ```
    `init-env.sh` creates `.env` from the example, locks it down, and generates `CRAWL4AI_API_TOKEN`, `SEARXNG_SECRET` and `AINODE_HINDSIGHT_API_KEY`. The first two are needed by the default profiles: Crawl4AI authenticates to the proxy with its token, and SearXNG signs its session cookies with the secret - the example settings file only holds a placeholder. The Hindsight key only matters when its profile is on, but generating it up front makes that a one-line change; the container refuses to start without it. `scripts/render-config.sh` refuses to run while any enabled profile's secret is empty, so you cannot get a half-working stack by accident. Then check three things:

    * **Host id.** `AINODE_USER_UID` is your `id -u`; it is compiled into the images, so set it before the first build. The GPU group ids (`getent group render`, `getent group video`, third field) are applied at container start, so a wrong value costs a restart, not a rebuild.
    * **`COMPOSE_PROFILES`** - which services this machine runs. Always on: `reverseproxy`. Optional: `ollama`, `prism`, `openwebui` (which brings `chroma`), `comfyui`, `kokoro`, `searxng`, `crawl4ai`, `strata`, `hindsight`, `hindsight-decider`; `llm` and `memory-manager` join only with the overlay described in [docs/memory-manager.md](memory-manager.md). The managed, preferred model server is the `llm` profile; it replaces managed `ollama`, `prism` and the old `muse` service. Standalone `ollama` and `prism` remain independent, unmanaged opt-ins. A service whose profile is not listed is neither built, nor pulled, nor started.
    * **`AINODE_GPU_ARCH`** if your card is not an RX 9070 XT: `gfx1100` for RX 7900 series, `gfx1201` for RX 9070.

    `WEBUI_SECRET_KEY` can stay empty; Open WebUI then generates and stores its own. Bonsai 2.5 is the optional standalone `prism` profile: add `prism` to `COMPOSE_PROFILES`, put the GGUF weights in `data/common/models/bonsai/`, and register them in `docker/llamacpp/models.ini`; the PrismML runtime is checksum-pinned and built into the `prism` image, so there is nothing to extract into `docker/llamacpp/` and no `PRISM_ENABLE` switch. See [AGENTS.md](../AGENTS.md). With the Memory Manager overlay, use the managed `llm` profile instead of `prism`/`ollama`; its private preset registry is `data/llm/models.ini`, populated with `scripts/llm-modelfile.py` or the dashboard's **Enroll LLM** (see [docs/memory-manager.md](memory-manager.md)).

    Build-time backends: `AINODE_LLM_BACKEND=vulkan` (default), `rocm`, or experimental `cuda` applies to the shared `docker/llm/Dockerfile` targets used by standalone `ollama`, standalone `prism` and managed `llm`. For managed `llm`, `AINODE_LLM_RUNTIME=llamacpp` (default) or `prism` chooses the runtime per preset; `rocm` builds only the Prism runtime into `llm`, so set `AINODE_LLM_RUNTIME=prism` there. Change one in `.env` and rebuild the affected image (for example `docker compose build ollama prism`, or `docker compose build llm memory-manager` with the overlay). ComfyUI is unaffected by these switches: it stays ROCm-only on v0.49.0. Setting `AINODE_LLM_BACKEND=rocm` preserves the older Ollama ROCm runtime when upgrading; `vulkan` is the new default.

    Then generate the nginx vhosts from their templates:
    ```bash
    scripts/render-config.sh
    ```
    This writes `data/reverseproxy/sites-enabled/*` (mode 600, they contain the bearer tokens) from `examples/reverseproxy/*`, skipping any vhost whose profile is off. Never edit the generated files; edit the templates and re-run it. `scripts/render-config.sh --check` tells you whether the live config matches the templates.

7.  **Build and run the stack:**
    ```bash
    # 1. Base image, built with your UID (required by every Python service)
    scripts/build-base.sh

    # 2. Build the services enabled in COMPOSE_PROFILES
    docker compose build

    # 3. Start them
    docker compose up -d
    ```
    `docker compose build` only builds what the profiles select. Start with `docker compose up` (no `-d`) the first time if you want to watch the startup output.

8.  **Access the interfaces:**
    *   Open WebUI is served through the reverse proxy on ports `80`/`443`.
    *   The Ollama API is published on `11434` when the standalone `ollama` profile runs.
    *   SearXNG is proxied as `http://searxng.localdomain`; its port is published on loopback only.
    *   The optional Prism / Bonsai 2.5 endpoint is at `http://ainode-prism:8080/v1` (LAN: `http://bonsai.localdomain`). It runs as its own `ainode-prism` container, standalone and unmanaged. With the Memory Manager overlay, the managed `llm` backend replaces it: use the manager aliases `http://ainode-memory-manager:11434` (native-compatible/OpenAI) and `http://ainode-memory-manager:8080/v1` (OpenAI), or host loopback `http://127.0.0.1:${AINODE_LLM_PORT:-19874}/v1`.
    *   Crawl4AI is at `http://crawl4ai.localdomain` (LAN; no credentials).
    *   Hindsight is at `http://hindsight.localdomain` (LAN; HTTP basic auth as the `hindsight` user). Host clients skip the proxy and use `http://127.0.0.1:8888` with the API key from `.env`.

    The definitive hostname list is `examples/reverseproxy/`. If you run AINode on localhost and have no LAN DNS, add this to `/etc/hosts`:
    ```configuration
    127.0.0.1   comfyui.localdomain        comfyui
    127.0.0.1   ollama.localdomain         ollama
    127.0.0.1   openwebui.localdomain      openwebui
    127.0.0.1   bonsai.localdomain         bonsai
    127.0.0.1   searxng.localdomain        searxng
    127.0.0.1   crawl4ai.localdomain       crawl4ai
    127.0.0.1   kokoro-fastapi.localdomain kokoro-fastapi
    127.0.0.1   strata.localdomain         strata
    127.0.0.1   hindsight.localdomain      hindsight
    ```
    Remove the entries for services you did not enable; their hostnames answer `404` on purpose.

9.  **Configure service URLs in Open WebUI:**
    `ENABLE_SIGNUP` is a `.env` variable: create the admin account, then set it to `false` and recreate Open WebUI (`docker compose up -d --no-deps openwebui`; a restart alone does not apply `.env` changes). Then add the internal endpoints:
    *   **SearXNG (web search):** `http://ainode-searxng:8080/search`
    *   **ComfyUI (image generation):** `http://ainode-comfyui:8188`
    *   **Ollama (LLM backend, standalone/unmanaged):** `http://ainode-ollama:11434`
    *   **Bonsai 2.5 / Prism (profile `prism`, standalone/unmanaged):** `http://ainode-prism:8080/v1`

    For Bonsai, choose **OpenAI** as the connection type, use that base URL, and any placeholder API key. With the Memory Manager overlay enabled, use the managed `llm` routes in [docs/memory-manager.md](memory-manager.md) instead: `http://ainode-memory-manager:11434/v1` or the `:8080/v1` OpenAI alias (and `:11434` for the limited native Ollama compatibility), with host loopback `http://127.0.0.1:${AINODE_LLM_PORT:-19874}/v1`.

Optional Bonsai 2.5 setup (weights, `models.ini`, Open WebUI connection) is documented in [AGENTS.md](../AGENTS.md); `ollama` and `prism` are independent standalone profiles, so the stack runs with Ollama alone, Prism alone, or both when unmanaged. For the managed stack, use `llm` and `memory-manager` with `compose.memory.yml`; its presets live in `data/llm/models.ini`.

When using the Memory Manager, turn on `managed_mode` in the [native image tool](../examples/openwebui/tools/native_image_gen_v2.py) so the gateway handles GPU switching. For standalone VRAM management, `examples/openwebui/tools/native_image_gen_v2.py` can be imported through **Workspace → Tools** in Open WebUI; it unloads Ollama, Bonsai and ComfyUI models before and after image generation. That tool is the right place for an unload, and the same rule applies to an agent: **do not set `keep_alive: 0` per request to keep VRAM free.** An agent makes one request per step, so a zero keep-alive reloads the weights from disk between tool calls; leave Ollama's default (5 minutes) or send a longer `keep_alive` while a session runs, and free the seat once with `docker exec ainode-ollama ollama stop <model>` when the GPU is needed for something else.

## Turning services on and off

`COMPOSE_PROFILES` decides what is *installed* (built, present, startable). Stopping and starting individual services is a separate, cheaper operation:

```bash
# stop ComfyUI temporarily, e.g. to give the GPU to a game
docker compose stop comfyui

# start it again (the profile has to be named when the container does not exist yet)
docker compose --profile comfyui up -d comfyui

# disable it for good: remove it from COMPOSE_PROFILES in .env, then
scripts/render-config.sh            # drops its vhost, so the hostname 404s
docker compose up -d --remove-orphans
```

What happens to what:

*   **Data survives everything.** `data/` is a bind mount, not a container layer, so stopping, removing or disabling a service never touches models, chats, custom nodes or the vector store.
*   **Images survive `stop` and `down`.** They are only removed by `docker compose down --rmi local` or `docker image prune`, which you should not need.
*   **Disabling a profile does not delete the image.** Re-enabling it is instant until you prune.
*   **A disabled service's hostname answers 404**, not 502: `scripts/render-config.sh` removes its vhost and the catch-all vhost answers instead. A 502 means the vhost exists but the container is down.

### Strata does not replace Ollama by itself

The `strata` profile adds a *second* inference server; it does not disable Ollama
or Prism and does not re-point Open WebUI. To make Strata
your main backend, stop Ollama (`docker compose stop ollama`) and add an **OpenAI**
connection in Open WebUI pointing at `http://ainode-strata:8080/v1` with the same
`STRATA_API_KEY`. Both engines want the same VRAM, so treat them as alternatives and
run one at a time unless you know the model fits twice.

### Memory: Hindsight and its decider (both CPU-only)

`hindsight` (retain / recall / reflect over an embedded PostgreSQL) and its optional
`hindsight-decider` (a 0.8B model that answers typed yes/no, score and choice questions
in one forward pass) run on the CPU and never open `/dev/kfd`, so neither uses
`x-common-render`. The GPU anchor exists to share PyTorch and the ROCm stack; neither
service loads a GPU runtime, and the decider's torch is the CPU-only wheel. Its image is
separate for the same reason it cannot use the anchor: the vendor's server needs Python
3.12+ while the Hindsight image ships 3.11, so there is no torch layer worth sharing.

```bash
# .env - the profiles, plus pointing the memory service at the decider
COMPOSE_PROFILES=searxng,crawl4ai,hindsight,hindsight-decider,ollama
AINODE_HINDSIGHT_DECISION_PROVIDER=hindsight

docker compose up -d --no-deps --no-build ollama          # the extractor runs here
# once: fetch the extraction model and import it into Ollama (3.14 GB)
hf download unsloth/Qwen3.5-4B-GGUF Qwen3.5-4B-Q5_K_M.gguf \
   --local-dir data/common/models/LLM/qwen3.5-4b
cp examples/ollama/qwen3.5-4b-hindsight.Modelfile \
   data/common/models/LLM/qwen3.5-4b/Modelfile
docker exec ainode-ollama sh -lc \
  'cd /models/LLM/qwen3.5-4b && ollama create qwen3.5-4b-hindsight -f Modelfile'

scripts/set-basic-auth.sh --user hindsight   # LAN password for the vhost
scripts/render-config.sh                     # adds the hindsight.localdomain vhost
docker compose up -d hindsight hindsight-decider
curl -s http://127.0.0.1:8888/health         # {"status":"healthy","database":"connected",...}
```

The bank lives in `data/hindsight/` and the 1.5 GiB of decider weights in
`data/decider/hs-decide-1-flash` (fetched on first start, resumable); both survive
rebuilds. Memory is data, so the service has two independent locks: an API key
(`AINODE_HINDSIGHT_API_KEY`, required - the container refuses to start without
one) and HTTP basic auth on the LAN vhost. The vhost injects the API key, so a
browser only needs the password; Hermes runs on the host and uses the loopback
port with the key. The vhost is not generated until both exist.

The LLM that extracts facts is entirely `.env`-driven (`AINODE_HINDSIGHT_LLM_*`):
the default is `qwen3.5-4b-hindsight`, a 4B model on Ollama imported from
[`examples/ollama/`](../examples/ollama/), so memory text never leaves the machine.
Consolidation prompts run 11-14k tokens, which is why that Modelfile asks for a
32k window; the ternary Bonsai 2.5 27B (`bonsai25-27b`, 6.2 GB, from the separate
`prism` profile) is the bigger alternative. Either default
is a real dependency: if the named model is not there, Hindsight still starts and
`/health` is green, but extraction fails. Prove the LLM path, not just the database, by posting a short text to the
no-persistence preview endpoint:
```bash
KEY=$(grep '^AINODE_HINDSIGHT_API_KEY=' .env | cut -d= -f2-)
curl -s -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"content":"The server room is in the basement."}' \
  http://127.0.0.1:8888/v1/default/banks/hermes/memories/dry-run-extract
```
A JSON answer with a non-zero `usage` means the LLM is reachable; a one-line
input can legitimately yield zero facts. A 500 or a timeout means it is not.
Any OpenAI-compatible endpoint works instead - see `.env.example` for an OpenCode
Go example (`deepseek-v4.1-flash`), which trades privacy for zero VRAM. Keep
observations on: clients recall that consolidated layer first, so with
consolidation off a populated bank still answers "No relevant memories found".

Decisions run on the CPU in bfloat16 — measured here at 0.17 s for a short request and
6.4 s for a consolidation-sized one, against 0.44 s and 12.3 s in float32 (the vendor's
CPU default, which also needs 5x the memory). Reflect and the mental models are off
until the decisions have been spot-checked; set `AINODE_HINDSIGHT_DECISION_PROVIDER=none`
to send everything back to the 27B. The decision model can also be hosted: set the
provider to `typesafe`, point the base URL at `https://opencode.ai/inference/systemone`
and the model at `jev-1.13-free` to use OpenCode's free System One endpoint instead of
the local container (`.env.example` has the full block).

Endpoints, settings and the bf16 measurements: [AGENTS.md](../AGENTS.md). Which model runs each memory stage and how long a memory actually takes to be processed: [docs/hindsight-memory-cost.md](hindsight-memory-cost.md).

## Updating an existing installation

See [UPGRADING.md](../UPGRADING.md). Short version: back up `data/`, `ssl/` and `.env`; pull; run `scripts/render-config.sh --check`; build only what changed; `docker compose up -d`. Never re-clone over an existing installation.

### Upgrading from the combined Ollama + Prism container

Ollama and Prism are now separate profiles and images (shared `docker/llm/Dockerfile`). `PRISM_ENABLE` is gone, the PrismML runtime is downloaded into the `prism` image at build time, and standalone Prism listens at `ainode-prism:8080/v1`. The managed Memory Manager gateway contract is unchanged.

1. Back up `data/`, `ssl/` and `.env`. The models in `data/ollama` and `data/common/models/bonsai/` are untouched.
2. Edit `.env`: remove `PRISM_ENABLE`; add `prism` to `COMPOSE_PROFILES` if you use Bonsai (keep `ollama` if you use Ollama). Choose the shared LLM backend before rebuilding: `AINODE_LLM_BACKEND=vulkan` (new default), `rocm` (the previous Ollama ROCm runtime), or experimental `cuda`.
3. After verification, archive the old extracted `docker/llamacpp/llama-prism-*` directory if present; it is no longer used. Keep `docker/llamacpp/models.ini` and the GGUF files in `data/common/models/bonsai/`.
4. Rebuild and recreate each affected service, one at a time:
   ```bash
   docker compose build ollama prism
   docker compose up -d --no-deps --no-build ollama
   docker compose up -d --no-deps --no-build prism
   ```
   Skip either line if that profile is disabled. `data/ollama`, `data/common/models/` and the old combined image stay on disk until pruned.
5. Regenerate the vhosts: `scripts/render-config.sh --reload`. The `bonsai.localdomain` vhost is now gated by the `prism` profile, not `PRISM_ENABLE`.
6. Update clients that used the old paired endpoint: Open WebUI's Bonsai OpenAI connection (`http://ainode-ollama:8080/v1` -> `http://ainode-prism:8080/v1`), and any Hindsight `AINODE_HINDSIGHT_LLM_BASE_URL` pointing at `ainode-ollama:8080/v1` to `ainode-prism:8080/v1`. Re-import the updated Open WebUI unload tool if you use it.
7. Memory Manager users: the preferred managed model server is now the `llm` profile, which replaces the old managed `ollama`, `prism` and `muse` services; standalone `ollama` and `prism` remain unmanaged opt-ins. See **Upgrading Memory Manager to the managed llm profile** below and [docs/memory-manager.md](memory-manager.md).

ComfyUI needs no part in this upgrade: it remains ROCm-only on v0.49.0, and its pin/update procedure is in [docs/comfyui-updates.md](comfyui-updates.md).

### Upgrading Memory Manager to the managed llm profile

The managed stack no longer runs Ollama, Prism or Muse as separate managed backends. One `llm` profile/container supervises the llama.cpp or PrismML runtime per preset, with a private preset registry at `data/llm/models.ini`. The standalone `ollama` and `prism` profiles remain opt-in for unmanaged installations without `compose.memory.yml`.

1. Back up `data/`, `.env` and `data/memory-manager/`. Keep `data/ollama/` (blobs are mounted at `/blobs` in `llm`) and `data/common/models/` (mounted at `/models`).
2. Populate `data/llm/models.ini` (`version = 1`, `[<id>]`, `model = /models/...gguf` or `/blobs/sha256-...`, optional `runtime = prism`, managed defaults `parallel = 1`, `cache-ram = 0`, `slot-save-path = /slots/llm`). Compile Ollama Modelfiles with `scripts/llm-modelfile.py --models-root data/common/models <paths> -o data/llm/models.ini`, copy/adapt `docker/llamacpp/models.ini` sections with `runtime = prism`, or add single presets through the dashboard's **Enroll LLM**.
3. In `data/memory-manager/config.json`, replace managed `ollama`/`prism`/`muse` backends with one `{"name":"llm","url":"http://llm:8080","model":"<id>","models":{"<id>":<peak_mib>},"slots":"/slots/llm"}`.
4. In `.env`, remove managed `ollama`, `prism` and `muse` from `COMPOSE_PROFILES` and remove `AINODE_MUSE_BACKEND`/`AINODE_MUSE_DIR` and Muse slot settings; add `llm` plus `memory-manager` and keep `COMPOSE_FILE=compose.yml:compose.memory.yml`. Set `AINODE_LLM_BACKEND=vulkan` (default), experimental `cuda`, or `rocm` (Prism only; also set `AINODE_LLM_RUNTIME=prism`); `AINODE_LLM_RUNTIME=llamacpp` is the default otherwise. Optional: `AINODE_LLM_PORT=19874` (host loopback), `AINODE_LLM_SLOT_MIB=8192` (tmpfs `llm-slots`).
5. Rebuild and recreate `llm` and `memory-manager` one at a time, then clients if needed, and `scripts/render-config.sh --reload`. Gateway aliases `ainode-memory-manager:11434` (limited native Ollama compatibility plus OpenAI) and `:8080/v1` (OpenAI) remain, with host loopback `http://127.0.0.1:${AINODE_LLM_PORT:-19874}/v1`. The `/api/*` adapter is not full Ollama; use `/v1` or a standalone unmanaged `ollama` profile for full Ollama behavior.

## Development

```bash
scripts/check-compose.sh          # did compose.yml drift from the tested golden config?
scripts/check-compose.sh --update # accept the current render as the new golden
scripts/render-config.sh --check  # do the live vhosts match their templates?
```

`tests/compose.golden.json` is rendered from a fixed environment (`tests/compose.test.env`), not your `.env`, and compared in a canonical form, so it is reproducible across compose versions and safe to run in CI.
