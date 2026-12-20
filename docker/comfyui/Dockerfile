# ==============================================================================
# ComfyUI Container
# ==============================================================================
# AI image/video generation backend using ComfyUI with AMD ROCm support.
# Provides the API backend for the ComfyChair Android application.
#
# Features:
#   - ComfyUI with ROCm 10.2 nightly GPU acceleration (Dynamic VRAM support)
#   - PyTorch with ROCm support (pip-based ROCm from AMD's whl-next nightly index)
#   - Pinned ROCm torch stack installed before the ComfyUI checkout
#   - Pre-installed dependencies for common custom nodes (COMFYUI_EXTRAS=full)
#   - bitsandbytes (quantization)
#
# Build args:
#   RENDER_GID      - Host's render group GID (for GPU access)
#   VIDEO_GID       - Host's video group GID (for GPU access)
#   USER_UID        - Container user UID (default 1000, for writable pip cache)
#   USER_GID        - Container group GID (default 100, for writable pip cache)
#   AINODE_GPU_ARCH - ROCm wheel device extra (default gfx1201)
#   COMFYUI_REF     - ComfyUI release tag to build (default v0.49.0)
#   COMFYUI_EXTRAS  - full (default, common custom-node deps) or core
# ==============================================================================

# ==============================================================================
# Dependency stage: pinned ROCm torch stack and optional node extras
# ==============================================================================
# This stage deliberately has no dependency on COMFYUI_REF or the ComfyUI
# checkout, so changing the app release never invalidates the multi-GB torch
# and custom-node dependency layers. The checkout happens in comfyui-src below
# and is copied into the final stage only after the core requirements are read.
FROM ainode-base:python313 AS comfyui-deps

# ------------------------------------------------------------------------------
# Build arguments for GPU group access and writable user cache mounts
# ------------------------------------------------------------------------------
ARG RENDER_GID=28
ARG VIDEO_GID=27
ARG USER_UID=1000
ARG USER_GID=100

# ------------------------------------------------------------------------------
# ROCm environment configuration
# ------------------------------------------------------------------------------
# ROCm libraries come from pip packages (TheRock), there is no system ROCm under /opt/rocm
# Do not set PYTORCH_HIP_ALLOC_CONF=expandable_segments:True - it breaks generation with Dynamic VRAM (HIP out of memory during VAE decode) and makes it slower

# MIOpen tuning mode (2 = fast, reduces startup time)
# See: https://github.com/ROCm/ROCm/issues/4742
ENV MIOPEN_FIND_MODE="2"

# Enable experimental AOTriton features for better performance
ENV TORCH_ROCM_AOTRITON_ENABLE_EXPERIMENTAL="1"

# ------------------------------------------------------------------------------
# System packages and GPU group setup
# ------------------------------------------------------------------------------
# Install system packages, then fix GPU group GIDs to match host system for
# proper /dev/kfd and /dev/dri access.
# ------------------------------------------------------------------------------
USER root
# Fix GPU group GIDs to match host, add user to GPU groups, ensure app
# directory ownership, and clean package cache.
RUN --mount=type=cache,target=/var/cache/pacman/pkg,sharing=locked pacman -Syu --noconfirm \
    && pacman -S --noconfirm \
        ffmpeg \
        git-lfs \
    && groupmod -g ${RENDER_GID} render \
    && groupmod -g ${VIDEO_GID} video \
    && usermod -aG render,video user \
    && chown -R user:users /home/user/app \
    && rm -rf /var/lib/pacman/sync/*

USER user
WORKDIR /home/user/app

# Initialize Git LFS for model downloads
RUN git lfs install

# ------------------------------------------------------------------------------
# Pinned ROCm PyTorch stack
# ------------------------------------------------------------------------------
# Installed before any ComfyUI checkout/requirements and independent of
# COMFYUI_REF, so bumping the app release does not rebuild this layer.
#
# PyTorch with ROCm 10.2 nightly from AMD's whl-next index (large download, separate layer for caching)
# Nightly instead of stable 7.14.1: the bundled ROCR 1.21 in 7.14.x wheels keeps one CPU core at 100% (ROCm/TheRock#7051), reportedly fixed in newer nightlies
# Stable fallback: "torch[device-${AINODE_GPU_ARCH}]==2.12.0+rocm7.14.1" "torchvision[device-${AINODE_GPU_ARCH}]==0.27.0+rocm7.14.1" "torchaudio==2.11.0+rocm7.14.1" from https://repo.amd.com/rocm/whl-multi-arch/
ARG AINODE_GPU_ARCH=gfx1201
# AINODE_GPU_ARCH selects the wheel's device extra: gfx1201 = RX 9070 XT (RDNA4),
# gfx1100 = RX 7900 XTX (RDNA3, what upstream targets). compose.yml passes it in
# from .env. PyPI stays as extra index for the regular dependencies.
RUN --mount=type=cache,target=/home/user/.cache/pip,uid=${USER_UID},gid=${USER_GID},sharing=locked \
    pip install --pre \
    "torch[device-${AINODE_GPU_ARCH}]==2.15.0a0+rocm10.2.0a20260918" \
    "torchvision[device-${AINODE_GPU_ARCH}]==0.30.0a0+rocm10.2.0a20260918" \
    "torchaudio==2.11.0.3+rocm10.2.0a20260918" \
    --index-url https://nightly.repo.amd.com/rocm/whl-next/ \
    --extra-index-url https://pypi.org/simple

# Keep later pip installs from replacing the ROCm build of PyTorch
RUN pip freeze | grep -i -E '^(torch|torchvision|torchaudio|triton)==' > /home/user/torch-constraints.txt
ENV PIP_CONSTRAINT="/home/user/torch-constraints.txt"

# ------------------------------------------------------------------------------
# Optional node extras
# ------------------------------------------------------------------------------
# full (default): dependencies for popular custom nodes, ComfyUI-Manager 4.6
# (the pin in ComfyUI v0.49.0 manager_requirements.txt), facexlib, SAM2 and
# bitsandbytes. core: only the pinned torch stack and ComfyUI core requirements.
ARG COMFYUI_EXTRAS=full

RUN case "${COMFYUI_EXTRAS}" in \
        full|core) ;; \
        *) echo "COMFYUI_EXTRAS must be 'full' or 'core'" >&2; exit 1 ;; \
    esac

# Dependencies for popular custom nodes (consolidated into single layer):
# comfyui-manager, matrix-nio, insightface, filterpy, onnxruntime,
# opencv-python-headless, ffmpeg-python, color-matcher, pywavelets, accelerate,
# diffusers, huggingface-hub, transformers, gguf, boto3, dill, fal_client, ftfy,
# imageio-ffmpeg, matplotlib, piexif, pykalman, pydantic, redis, replicate, timm,
# ultralytics and segment_anything.
RUN --mount=type=cache,target=/home/user/.cache/pip,uid=${USER_UID},gid=${USER_GID},sharing=locked \
    if [ "${COMFYUI_EXTRAS}" = "full" ]; then \
        pip install \
            comfyui-manager==4.6 \
            matrix-nio \
            insightface \
            filterpy \
            onnxruntime \
            opencv-python-headless \
            ffmpeg-python \
            color-matcher \
            pywavelets \
            accelerate \
            diffusers \
            huggingface-hub \
            transformers \
            gguf \
            boto3 \
            dill \
            fal_client \
            ftfy \
            imageio-ffmpeg \
            matplotlib \
            piexif \
            pykalman \
            "pydantic>=2.0,<3.0" \
            redis \
            replicate \
            timm \
            ultralytics \
            segment_anything; \
    fi

# facexlib requires PEP 517 build
RUN --mount=type=cache,target=/home/user/.cache/pip,uid=${USER_UID},gid=${USER_GID},sharing=locked \
    if [ "${COMFYUI_EXTRAS}" = "full" ]; then \
        pip install --use-pep517 facexlib; \
    fi

# SAM2 from GitHub (not on PyPI). Disable its CUDA extension build and skip
# pip's isolated build env: SAM2's pyproject build-system requires torch>=2.5.1,
# so build isolation would download NVIDIA CUDA torch from PyPI instead of
# reusing the installed ROCm torch stack.
RUN --mount=type=cache,target=/home/user/.cache/pip,uid=${USER_UID},gid=${USER_GID},sharing=locked \
    if [ "${COMFYUI_EXTRAS}" = "full" ]; then \
        SAM2_BUILD_CUDA=0 pip install --no-build-isolation \
            git+https://github.com/facebookresearch/sam2; \
    fi

# bitsandbytes with ROCm support
RUN --mount=type=cache,target=/home/user/.cache/pip,uid=${USER_UID},gid=${USER_GID},sharing=locked \
    if [ "${COMFYUI_EXTRAS}" = "full" ]; then \
        pip install bitsandbytes; \
    fi

# ==============================================================================
# ComfyUI source checkout (independent stage, late in the build)
# ==============================================================================
# Keep this in sync with `COMFYUI_REF` in docker/comfyui/Dockerfile.update,
# which is the cheap way to move an existing image to a new release without
# re-downloading PyTorch or the node extras (see that file and
# docs/comfyui-updates.md).
FROM ainode-base:python313 AS comfyui-src

ARG COMFYUI_REF=v0.49.0

USER user
WORKDIR /home/user

RUN git clone --depth 1 --branch "${COMFYUI_REF}" \
        https://github.com/comfyanonymous/ComfyUI.git /home/user/comfyui-src

# ==============================================================================
# Final image
# ==============================================================================
FROM comfyui-deps AS comfyui

ARG USER_UID=1000
ARG USER_GID=100

USER user
WORKDIR /home/user/app

# Copy only requirements.txt first: a COMFYUI_REF bump invalidates this and the
# core requirements layer, while the torch stack and node extras above stay
# cached. The full checkout (including .git, needed by Dockerfile.update) is
# copied at the very end.
COPY --from=comfyui-src --chown=user:users \
    /home/user/comfyui-src/requirements.txt /home/user/app/requirements.txt

RUN --mount=type=cache,target=/home/user/.cache/pip,uid=${USER_UID},gid=${USER_GID},sharing=locked \
    pip install -r requirements.txt

COPY --from=comfyui-src --chown=user:users \
    /home/user/comfyui-src /home/user/app

# ------------------------------------------------------------------------------
# Container startup
# ------------------------------------------------------------------------------
# --listen 0.0.0.0       : Accept connections from any interface (required for Docker)
# --port 8188            : Default ComfyUI port
# --temp-directory       : Use tmpfs for temporary files
# --preview-method       : Enable auto preview generation
# --async-offload        : Overlap weight offloading with computation (2 streams)
# --enable-dynamic-vram  : Load model weights on demand, spilling to RAM when VRAM runs out
# --fast-disk            : Disk-backed dynamic loading and offload over unpinned RAM (helps with fast NVMe)
# --enable-manager       : Enable ComfyUI-Manager (requires comfyui-manager; core builds
#                          log a warning and continue with it disabled)
# ------------------------------------------------------------------------------
CMD ["python", "./main.py", \
     "--listen", "0.0.0.0", \
     "--port", "8188", \
     "--temp-directory", "/tmp", \
     "--preview-method", "auto", \
     "--async-offload", \
     "--enable-dynamic-vram", \
     "--fast-disk", \
     "--enable-manager"]
