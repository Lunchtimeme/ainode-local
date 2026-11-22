# Ollama models used by the stack

The Modelfiles here are importable as-is. Their `FROM` line names the GGUF by its
**container** path (`/models/...`), because `ollama create` runs inside the
`ainode-ollama` container, where `data/common/models` is mounted at `/models`. Copy
a Modelfile into the model's own directory under `data/common/models/LLM/<name>/`
next to the weights, then create it there.

## qwen3.5-4b-hindsight.Modelfile

The stack's default model for Hindsight's fact extraction and consolidation calls.
`hindsight` is healthy without it and extracts nothing, so this import is a real
install step, not an optimisation. It is small enough — 3.14 GB of weights,
~4.1 GiB of VRAM at 32k context measured — to sit next to a browser or a ComfyUI
session on a 16 GB card, and it is the seat the numbers in
[`docs/hindsight-memory-cost.md`](../../docs/hindsight-memory-cost.md) were measured
on.

```bash
# 1. Weights first (3.14 GB, one file):
mkdir -p data/common/models/LLM/qwen3.5-4b
hf download unsloth/Qwen3.5-4B-GGUF Qwen3.5-4B-Q5_K_M.gguf \
   --local-dir data/common/models/LLM/qwen3.5-4b
# ...or fetch the same file with curl from huggingface.co/unsloth/Qwen3.5-4B-GGUF/resolve/main/
cp examples/ollama/qwen3.5-4b-hindsight.Modelfile \
   data/common/models/LLM/qwen3.5-4b/Modelfile

# 2. Import it inside the running container (the FROM path is container-relative)
docker exec ainode-ollama sh -lc \
  'cd /models/LLM/qwen3.5-4b && ollama create qwen3.5-4b-hindsight -f Modelfile'

# 3. Point the memory service at it, then recreate that one service
#      AINODE_HINDSIGHT_LLM_PROVIDER=openai   # the compose default; `ollama` also works
#      AINODE_HINDSIGHT_LLM_BASE_URL=http://ainode-ollama:11434/v1
#      AINODE_HINDSIGHT_LLM_MODEL=qwen3.5-4b-hindsight
#      AINODE_HINDSIGHT_LLM_MAX_CONCURRENT=1
docker compose up -d --no-deps hindsight
```

Verify the wiring, not just the container:

```bash
docker exec ainode-ollama ollama list                      # the model exists
KEY=$(grep '^AINODE_HINDSIGHT_API_KEY=' .env | cut -d= -f2-)
curl -s -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"content":"The server room is in the basement."}' \
  'http://127.0.0.1:8888/v1/default/banks/<bank>/memories/dry-run-extract'
```

A JSON answer with a non-zero `usage` means the model is reachable and parsing. A
one-line input can legitimately yield zero facts; a 500 or a timeout means the
provider block is wrong.

## What is deliberately not here

The decider (`hs-decide-1-flash`) has no Modelfile and cannot have one: it is a typed
decision model that answers `POST /v1/systemone` with one probability per option, not
a generator, and Ollama serves generation. Its "CPU version" is the environment of
the `hindsight-decider` container — see
[`docs/hindsight-memory-cost.md`](../../docs/hindsight-memory-cost.md) and the
`hindsight-decider` variables in `.env.example`.

## A note on model licensing

Every model referenced by this stack is downloaded by you, from its publisher, under
that publisher's licence. Nothing here redistributes weights, and `data/` is
gitignored. Check a licence before you build a service around it — several open-weight
releases restrict use in some territories.
