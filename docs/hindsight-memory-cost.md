# What a memory costs

A `retain` call returns in milliseconds. The work — extracting facts, then
consolidating them — happens in background jobs afterwards, and those jobs are the
only part of this stack that does something with no request waiting on it. This page
records which model does what, and how long each stage actually takes on a bank in
daily use, so the wait can be sized instead of guessed.

Everything numeric below was measured on the reference installation (RX 9070 XT,
Ryzen 9 9950X3D, 8 CPU threads for the decider) after three days of ordinary agent
use, running the default 4B extraction model. Swap in the 27B and every latency row
below grows; re-measuring on your own bank takes two commands at the end of this
page.

## Models

| Stage | Model | Where | Params | Weights on disk |
|---|---|---|---|---|
| Fact extraction, consolidation, reflect | any OpenAI-compatible chat model (`AINODE_HINDSIGHT_LLM_*`) | GPU: Ollama or Bonsai | — | — |
| Embeddings | `BAAI/bge-small-en-v1.5` | CPU, in-process | 33M | 130 MB (fp32) |
| Reranking | `hindsight-ai/hs-rerank-1` | CPU, in-process | 114M | 230 MB (fp16) |
| Typed decisions | `hs-decide-1-flash` | CPU, own container | 752M | 1.5 GiB (bf16) |

The extraction model is the one real choice, and the stack's default is Qwen3.5-4B at
Q5_K_M (`qwen3.5-4b-hindsight`, 3.14 GB, imported from `examples/ollama/`): small
enough to share a 16 GB card, and reliable at filling a JSON schema. Its 32k window is
the point — consolidation prompts sit between 11k and 14k tokens (13k median in the
table below), which leaves no headroom in a 16k window for the reply — and decode is
bandwidth-bound, so 3 GB of 5-bit weights answers faster than 7 GB of 1.6-bit ones.
The alternative is the ternary Bonsai 2 27B router at 16k (`bonsai2-27b-16k`, 7.2 GB):
more weight for harder merges, slower on every row below, and less VRAM left for
ComfyUI. Its successor `bonsai25-27b-32k` (6.2 GB) is the current preset and decodes
faster, but these rows were measured on the 2 and are kept as the honest baseline;
on the consolidation prompt the 2.5 took 23.5 s against the 4B's 17.2 s. Both keep memory text on the machine, and one `.env` block switches between
them.

## The wait, end to end

Jobs are recorded in the service's own database and are not pruned; this bank has
three days of them. 32 retained documents produced 1,536 memory units, 33,346 links
and 852 consolidated observations.

| Job | n | median | p90 | longest |
|---|---|---|---|---|
| `retain` (fact extraction) | 63 | 20 s | 83 s | 15.5 min |
| `consolidation` | 56 | 76 s | 405 s | 15.5 min |

So a memory is a fact in the bank after roughly **20 seconds**, and it reaches the
consolidated observation layer that recall reads after roughly **1.6 minutes**.
The distribution matters more than the median: 44 of the 63 retentions finished in
under 30 s. The tail is batches and cold starts — the longest retain is a single
extraction call that began with the model loading into empty VRAM (Ollama counts the
load in the call), and consolidations in the same window queued behind it. Treat
those 15-minute figures as a stall, not as the cost of a large memory. Consolidation
is the expensive stage because it re-reads the candidate set, so its cost tracks the
size of the bank rather than the size of the memory just written.

Recall is the call an agent actually waits on: **2.7-3.0 s** for a query returning
about 80 results, dominated by the CPU reranker below.

## Per call

A different window, on purpose: Hindsight prunes its model-call log after a day
(`retention_days` in the stats response), so this table is the last 24 hours of the
same installation and its counts do not pair up with the job counts above.

| Call | n | median | p90 | Median tokens |
|---|---|---|---|---|
| Extract facts | 48 | 19.7 s | 47 s | 2.8k in / 0.9k out |
| Consolidation | 57 | 17.4 s | 27 s | 13k in / 1.4k out |
| Decider triage | 330 | 11.7 s | 22.5 s | 3.6k in / 0 out |
| Embed a document | 79 | 33 ms | 114 ms | — |
| Embed a query | 76 | 32 ms | 49 ms | — |
| Rerank | 18 | 4.2 s | 6.6 s | — |

Over that day: 610 model calls, 2.09M tokens — the table accounts for 608 of them;
the other two are one dedup call and one consolidation that errored. **330 of the 610 calls — 54% — and 57%
of the input tokens went to the 0.8B decider on the CPU**, so more than half the
memory pipeline never touches the chat model, and 1.19M prompt tokens were never
prefilled by it. The trade is wall clock: those calls took a median of 11.7 s, which
is slower than a 4B generation and costs nothing on the GPU.

Read that row carefully. Its `duration_ms` is measured from the decision's own
enqueue, and Hindsight fires consolidation triage as a burst against a single-request
CPU server, so eight decisions of ~2 s each log as 2.2 / 4.2 / 6.2 / … seconds. A
single un-queued decision costs **0.17 s** on a short state and **6.4 s** at 6.6k
tokens on 8 threads in bfloat16; the same two requests in float32, the vendor's CPU
default, take 0.44 s and 12.3 s and hold 3.3 GB resident instead of 0.6 GB. Switch
`AINODE_DECIDER_DTYPE` and `AINODE_DECIDER_MEM` together, never one of them.

None of this is rated in tokens per second on purpose. Prefill throughput makes a
long consolidation look cheap while the agent is waiting minutes for the observation
to appear; the numbers that decide whether an agent feels responsive are the job wall
clocks above and the recall latency.

## Why the decider is a container, not a Modelfile

`hs-decide-1-flash` is not a chat model. It takes a state plus typed questions
(`noul` yes/no, `score`, `choice`) and returns one probability per option in a single
forward pass at `POST /v1/systemone`; `usage.output_tokens` is always 0. Ollama and
llama.cpp serve generation, not that request shape, so there is no Modelfile for it —
one would describe a model that answers the wrong question, slowly.

Its CPU definition is container environment instead, and that is the whole "CPU
version":

```ini
HS_DECIDE_DTYPE=bfloat16              # float32 needs 2x the time and 5x the RAM
OMP_NUM_THREADS=8                     # one CCD; spanning two costs more than it buys
HS_DECIDE_MAX_REQUEST_TOKENS=7168     # must equal the client's limit
```

The entrypoint fetches the 1.5 GiB of weights once into `data/decider/`, so a
recreate never re-downloads them. What *can* be a Modelfile is the extraction model:
`examples/ollama/` holds one for Qwen3.5-4B, and `docker/llamacpp/models.ini` is the
equivalent for the ternary Bonsai router.

## Measuring your own bank

Logging is off by design in this stack (`logging: driver: none`), so Hindsight's own
request log is the record. Every model call is there with provider, model, scope,
status, duration and tokens:

```bash
KEY=$(grep '^AINODE_HINDSIGHT_API_KEY=' .env | cut -d= -f2-)
curl -s -H "Authorization: Bearer $KEY" \
  'http://127.0.0.1:8888/v1/default/banks/<bank>/llm-requests?limit=20'
curl -s -H "Authorization: Bearer $KEY" \
  'http://127.0.0.1:8888/v1/default/banks/<bank>/llm-requests/stats'
```

Job wall clock is not in that log — it is in the service's own `async_operations`
table. Read it with the image's Python, which already has the driver:

```bash
docker exec -i ainode-hindsight /app/api/.venv/bin/python - <<'PY'
import asyncio, json, asyncpg

async def main():
    inst = json.load(open("/home/hindsight/.pg0/instances/hindsight/instance.json"))
    db = await asyncpg.connect(host="/tmp", port=inst["port"], user=inst["username"],
                               password=inst["password"], database=inst["database"])
    sec = "extract(epoch from (completed_at - created_at))"
    rows = await db.fetch(f"""
        select operation_type, count(*) n,
               round(percentile_cont(0.5) within group (order by {sec})::numeric, 1) p50,
               round(percentile_cont(0.9) within group (order by {sec})::numeric, 1) p90,
               round(max({sec})::numeric, 1) mx
          from public.async_operations where status = 'completed'
         group by 1 order by 2 desc""")
    for r in rows:
        print(f"{r['operation_type']:16} n={r['n']:4} p50={r['p50']:>7}s "
              f"p90={r['p90']:>7}s max={r['mx']:>7}s")
    await db.close()

asyncio.run(main())
PY
```

`GET /v1/default/banks/<bank>/stats` gives the shape of the bank itself
(`total_nodes`, `total_links`, `total_observations`, `pending_operations`,
`failed_operations`), which is what makes the two tables above comparable across
installations: same counts, same wait.
