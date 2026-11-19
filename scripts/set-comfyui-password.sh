#!/usr/bin/env bash
# ==============================================================================
# set-comfyui-password.sh - backwards-compatible wrapper around set-basic-auth
# ==============================================================================
# The htpasswd file is shared by every basic-auth vhost now (ComfyUI and
# Hindsight), so the writer is scripts/set-basic-auth.sh. This name is kept
# because the README and older notes refer to it.
#
# Usage: scripts/set-comfyui-password.sh [--user NAME] [--stdin]
# ==============================================================================
set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
exec "$SCRIPT_DIR/set-basic-auth.sh" "$@"
