# AINode

Run AI on your own PC. Start with a chat model, then add image generation, web search, speech or long-term memory. The Memory Manager makes room on your graphics card when you switch models.

## Run your first model

For a **fresh Linux install** with one AMD GPU (12 GB VRAM or more recommended), install Git, Docker with Compose 2.24.4+, curl, jq and OpenSSL. Run these commands as a user who can use Docker, **without sudo**. The download includes a 3.1 GB Qwen model and two container images.

```bash
git clone https://github.com/Lunchtimeme/ainode-local.git ainode
cd ainode
scripts/first-model.sh
```

Ask Qwen to explain the setup. This sends the public setup guide to your **local** model, not to a cloud service:

```bash
jq -n --rawfile guide docs/setup.md '{model:"qwen3.5-4b-hindsight",stream:false,think:false,
  prompt:($guide + "\nI installed only llm and memory-manager. What can I add next? Explain in plain English.")}' |
  curl -fsS http://127.0.0.1:19874/api/generate --json @- | jq -r '.response // .error'
```

Open the [dashboard](http://127.0.0.1:8787/) to switch models or free the GPU. Paste the key from `data/memory-manager/manager.key` once. Keep it private. For a chat app, choose **OpenAI-compatible**, enter `http://127.0.0.1:19874/v1` and select `qwen3.5-4b-hindsight`.

[Other setups and services](docs/setup.md) · [Memory Manager](docs/memory-manager.md) · [Tray icon](desktop/tray/) · [Upgrading](UPGRADING.md)

Based on [ainode-rocm](https://github.com/legal-hkr/ainode-rocm).
