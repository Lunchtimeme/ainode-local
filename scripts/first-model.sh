#!/usr/bin/env bash
# Fresh, local-only installation. No proxy, LAN listeners or other profiles.
set -euo pipefail
cd -- "$(dirname -- "$0")/.."
for cmd in docker openssl curl jq; do command -v "$cmd" >/dev/null || { echo "Missing $cmd" >&2; exit 1; }; done
docker compose version >/dev/null
docker info >/dev/null
shopt -s nullglob
cards=(/sys/class/drm/card*/device/mem_info_vram_total)
if (( EUID == 0 || ${#cards[@]} != 1 )) || [[ -e compose.override.yml ]]; then
    echo 'Use a normal user, one AMD GPU and a fresh checkout. Otherwise see docs/memory-manager.md.' >&2
    exit 1
fi
# Compose identifies projects by name, not checkout path. Never adopt another
# installation, even if its containers are stopped or only its volumes remain.
project=${AINODE_PROJECT:-ainode}
prefix=${AINODE_PREFIX:-ainode}
export COMPOSE_PROJECT_NAME="$project"
export COMPOSE_FILE=compose.yml:compose.memory.yml COMPOSE_PROFILES=llm,memory-manager
export AINODE_LLM_BACKEND=vulkan
label="label=com.docker.compose.project=$project"
containers=$(docker ps -aq --filter "$label")
volumes=$(docker volume ls -q --filter "$label")
networks=$(docker network ls -q --filter "$label")
names=$(docker ps -a --format '{{.Names}}')
if [[ ! -f data/.first-model-pending ]]; then
    if [[ -n $containers$volumes$networks ]] || grep -Fxq -e "$prefix-llm" -e "$prefix-memory-manager" <<<"$names"; then
        echo 'An AINode deployment already exists. See UPGRADING.md. Nothing changed.' >&2
        exit 1
    fi
else
    for id in $containers; do
        owner=$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project.working_dir"}}' "$id")
        [[ $owner == "$PWD" ]] || { echo 'Project belongs to another checkout.' >&2; exit 1; }
    done
fi
model=Qwen3.5-4B-Q5_K_M.gguf
dir=data/common/models/LLM/qwen3.5-4b
if [[ ! -e .env && ! -e data ]]; then
    umask 077
    scripts/init-env.sh
    sed -i -e 's/^COMPOSE_PROFILES=.*/COMPOSE_PROFILES=llm,memory-manager/' \
        -e "s/^AINODE_USER_UID=.*/AINODE_USER_UID=$(id -u)/" .env
    {
        echo 'COMPOSE_FILE=compose.yml:compose.memory.yml'
        echo "AINODE_RENDER_GID=$(stat -c %g /dev/dri/renderD* | head -1)"
        echo "AINODE_VIDEO_GID=$(stat -c %g /dev/dri/card* | head -1)"
    } >> .env
    mkdir -p "$dir" data/ollama/models/blobs
    scripts/init-memory-manager.sh
    jq '.backends |= map(select(.name == "llm"))' examples/memory-manager/config.json >data/memory-manager/config.json
    touch data/.first-model-pending
elif [[ ! -f data/.first-model-pending ]]; then
    echo 'Existing installation: see docs/memory-manager.md. Nothing changed.' >&2
    exit 1
fi
docker compose config -q
if [[ ! -e $dir/$model ]]; then
    curl -fL --retry 3 -C - -o "$dir/$model.part" "https://huggingface.co/unsloth/Qwen3.5-4B-GGUF/resolve/main/$model"
    echo "8814232b85594dcd46c50e5b8b29324a7efe9e746edbe8a3d1df3d3fce7aad39  $dir/$model.part" | sha256sum -c -
    mv "$dir/$model.part" "$dir/$model"
fi
docker compose up -d --no-deps --no-recreate --build llm
docker compose up -d --no-deps --no-recreate --build memory-manager
curl -fsS --retry 5 --retry-connrefused "http://127.0.0.1:${AINODE_LLM_PORT:-19874}/v1/models" | jq -e 'any(.data[]; .id == "qwen3.5-4b-hindsight")' >/dev/null
echo 'Testing the first reply. This can take a minute.'
curl -fsS --max-time 300 "http://127.0.0.1:${AINODE_LLM_PORT:-19874}/api/generate" \
    --json '{"model":"qwen3.5-4b-hindsight","stream":false,"think":false,"prompt":"Reply with hello.","options":{"num_predict":32}}' |
    jq -e '.done and (.response | length > 0)' >/dev/null
rm data/.first-model-pending
echo 'Ready. Run the chat command in README.md.'
