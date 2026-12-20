# ComfyUI updates and image rebuilds

This document covers how the ComfyUI image is built, which versions are pinned,
and how to move to a new upstream ComfyUI release safely. The current app pin is
**ComfyUI v0.49.0** in both `docker/comfyui/Dockerfile` and
`docker/comfyui/Dockerfile.update`.

## Build layout

`docker/comfyui/Dockerfile` is split into three stages:

1. `comfyui-deps` installs the pinned ROCm PyTorch stack first, generates
   `/home/user/torch-constraints.txt`, and then installs the optional
   custom-node extras. Nothing in this stage depends on `COMFYUI_REF`.
2. `comfyui-src` clones ComfyUI at `COMFYUI_REF` in an independent stage.
3. `comfyui` copies only `requirements.txt` from the source stage, installs the
   core requirements, and copies the full checkout (including `.git`) last.

As a result, changing `COMFYUI_REF` in a normal rebuild invalidates the source
checkout, the core requirements layer and the final copy, but keeps the torch
stack and custom-node extras cached. The overlay image
(`Dockerfile.update`) is still the cheapest path for an already-built image: it
only replaces the checkout, the core requirements, and ComfyUI-Manager when the
base image has it.

## Current pins

| Component | Pin | Notes |
|---|---|---|
| ComfyUI | `v0.49.0` | `ARG COMFYUI_REF` in both Dockerfiles; keep in sync with the compose/.env default. |
| torch | `2.15.0a0+rocm10.2.0a20260918` | Existing known-working ROCm 10.2 nightly from `https://nightly.repo.amd.com/rocm/whl-next/`. |
| torchvision | `0.30.0a0+rocm10.2.0a20260918` | Same wheel set as torch. |
| torchaudio | `2.11.0.3+rocm10.2.0a20260918` | Same wheel set as torch. |
| GPU wheel extra | `AINODE_GPU_ARCH=gfx1201` | RX 9070 XT/RDNA4 default; `gfx1100` for RX 7900 XTX/RDNA3. |
| ComfyUI-Manager | `comfyui-manager==4.6` | Matches ComfyUI v0.49.0 `manager_requirements.txt` (`comfyui_manager==4.6`). Installed only with `COMFYUI_EXTRAS=full`. |

The ROCm torch pins were intentionally left unchanged for this app update. They
are the known-working set for this stack; the nightly is used because the
bundled ROCR in the stable 7.14.x wheels keeps a CPU core busy
(`ROCm/TheRock#7051`). The stable fallback (`torch 2.12.0+rocm7.14.1`,
`torchvision 0.27.0+rocm7.14.1`, `torchaudio 2.11.0+rocm7.14.1` from
`https://repo.amd.com/rocm/whl-multi-arch/`) is recorded in the Dockerfile
comment. Upgrading the torch stack is a separate change: update all three pins
together, rebuild, and test generation on the target GPU.

## Upstream requirements checked for v0.49.0

Compared with v0.44.0, ComfyUI v0.49.0's `requirements.txt`:

- keeps `torch` and `torchvision` unpinned, so the inherited
  `PIP_CONSTRAINT=/home/user/torch-constraints.txt` is what protects the ROCm
  stack from being replaced by PyPI/CUDA wheels;
- adds core packages including `comfy-aimdo==0.6.2`, `comfy-kitchen==0.2.44`,
  `comfy-angle`, `torchsde`, `av>=17.1.0`, `blake3`, `simpleeval>=1.0.0` and
  the pinned frontend/template/docs packages;
- has no `torchaudio` requirement (the installed ROCm torchaudio remains
  constrained if anything else asks for it).

v0.49.0's `manager_requirements.txt` pins `comfyui_manager==4.6`. The
`--enable-manager` flag still exists in v0.49.0 and requires the
`comfyui_manager` package; a `core` build does not install it, so ComfyUI logs a
warning and continues with the manager disabled. The startup flags used by the
container (`--listen`, `--port`, `--temp-directory`, `--preview-method`,
`--async-offload`, `--enable-dynamic-vram`, `--fast-disk`, `--enable-manager`)
are all still present in v0.49.0 `comfy/cli_args.py`.

The overlay works on top of an older full or core image: it inherits the
constraint file and `/home/user/venv`, installs the v0.49.0 core requirements,
and applies `manager_requirements.txt` only when `comfyui_manager` is already
importable. If you need new node extras, do a full rebuild instead.

## `COMFYUI_EXTRAS`

- `full` (default): installs the custom-node dependency set, including
  `comfyui-manager==4.6`, `facexlib`, `SAM2` and `bitsandbytes`. This matches
  the previous image's feature set.
- `core`: installs only the pinned torch stack and ComfyUI's core
  `requirements.txt`. The container still starts; ComfyUI-Manager is disabled
  automatically because its package is absent.

Build with `--build-arg COMFYUI_EXTRAS=core` for a lean image, or leave the
default for the full node set.

## SAM2 and NVIDIA wheel avoidance

SAM2 is installed from GitHub, not PyPI. Two safeguards keep it from pulling a
CUDA/NVIDIA stack into the ROCm image:

- `SAM2_BUILD_CUDA=0` disables its optional CUDA extension build (SAM2 still
  works for normal use; some post-processing functionality may be limited).
- `pip install --no-build-isolation` makes the build use the already-installed
  ROCm torch. SAM2's `pyproject.toml` lists `torch>=2.5.1` as a build
  requirement, so pip's isolated build environment would otherwise download a
  CUDA torch wheel from PyPI. The inherited `PIP_CONSTRAINT` keeps SAM2's
  runtime dependency resolution on the ROCm pins as well.

## Cache mounts

All pip cache mounts use `uid=${USER_UID},gid=${USER_GID}` (defaults `1000` and
`100`, matching `docker/base`) plus `sharing=locked`, so the non-root `user` can
write to `/home/user/.cache/pip` and concurrent builds do not corrupt it. The
pacman cache mount runs as root and is locked as well. If you build the base
image with custom `USER_UID`/`USER_GID`, pass the same values to the ComfyUI
build.

## Safe update procedure

1. Pick the new upstream tag (for example `v0.50.0`). Check its
   `requirements.txt`, `manager_requirements.txt` and `comfy/cli_args.py` on
   GitHub for new pinned packages, changed manager requirements, or renamed
   startup flags. Confirm Python 3.13 wheels exist for any new compiled package.
2. Update `COMFYUI_REF` in both `docker/comfyui/Dockerfile` and
   `docker/comfyui/Dockerfile.update`, and keep the compose/.env default in
   sync (the compose pin check compares those defaults).
3. Try the cheap overlay first on an existing image:

   ```sh
   docker build -f docker/comfyui/Dockerfile.update \
       --build-arg BASE_IMAGE=ainode-comfyui:latest \
       --build-arg COMFYUI_REF=v0.49.0 \
       -t ainode-comfyui:latest ./docker/comfyui
   docker compose up -d --no-deps comfyui
   ```

4. If the new release needs new node extras, a different `COMFYUI_EXTRAS`
   value, or a torch change, do a full rebuild instead:

   ```sh
   docker compose build comfyui
   # or explicitly: docker build -f docker/comfyui/Dockerfile \
   #   --build-arg COMFYUI_EXTRAS=full -t ainode-comfyui:latest .
   ```

5. Smoke-test the API and a generation workflow on the target GPU. If the
   release regresses, rebuild/run the previous image tag or overlay back to the
   old `COMFYUI_REF`; the ROCm torch stack and node extras stay unchanged.
