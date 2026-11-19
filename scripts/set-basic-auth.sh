#!/usr/bin/env bash
# ==============================================================================
# set-basic-auth.sh - add or reset one user in the reverse proxy's htpasswd file
# ==============================================================================
# ComfyUI and Hindsight sit behind HTTP basic auth at the proxy. Their
# credentials are apr1 hashes of the form $apr1$salt$hash, which CANNOT live in
# .env: compose applies ${} interpolation and every '$' in the hash is read as
# a (missing) variable, collapsing the value. So the hashes stay in a file:
# data/reverseproxy/htpasswd/.htpasswd (gitignored), and this script is the only
# thing that writes it.
#
# Other users in the file are preserved, so adding Hindsight does not reset the
# ComfyUI password.
#
# Usage:
#   scripts/set-basic-auth.sh --user hindsight          prompt for a password
#   scripts/set-basic-auth.sh --user comfyui --stdin    read one line from stdin
# ==============================================================================
set -euo pipefail

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(dirname -- "$SCRIPT_DIR")
HTPASSWD=${AINODE_HTPASSWD:-$ROOT/data/reverseproxy/htpasswd/.htpasswd}

USER_NAME=comfyui
FROM_STDIN=0
while [ $# -gt 0 ]; do
    case $1 in
        --user) USER_NAME=${2:?--user needs a value}; shift 2 ;;
        --stdin) FROM_STDIN=1; shift ;;
        -h|--help) sed -n '2,22p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
        *) echo "unknown argument: $1" >&2; exit 2 ;;
    esac
done

case $USER_NAME in
    ''|*[!A-Za-z0-9._-]*) echo "refusing user name '$USER_NAME': use letters, digits, dot, dash, underscore" >&2; exit 2 ;;
esac

if [ "$FROM_STDIN" = 1 ]; then
    IFS= read -r PW
else
    printf 'Password for %s: ' "$USER_NAME" >&2
    IFS= read -rs PW
    printf '\nRepeat: ' >&2
    IFS= read -rs PW2
    printf '\n' >&2
    [ "$PW" = "$PW2" ] || { echo "passwords do not match" >&2; exit 1; }
fi

[ -n "$PW" ] || { echo "empty password refused" >&2; exit 1; }

mkdir -p "$(dirname "$HTPASSWD")"
umask 077
# apr1 keeps this readable by nginx on Arch (openssl passwd -apr1 == htpasswd -m)
HASH=$(printf '%s\n' "$PW" | openssl passwd -apr1 -stdin)

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
if [ -f "$HTPASSWD" ]; then
    grep -v "^${USER_NAME}:" "$HTPASSWD" > "$tmp" || true
fi
printf '%s:%s\n' "$USER_NAME" "$HASH" >> "$tmp"
cat "$tmp" > "$HTPASSWD"
chmod 644 "$HTPASSWD"   # the container's nginx runs as root; the *file* is
                        # only as secret as the directory it lives in
echo "wrote $HTPASSWD for user $USER_NAME" >&2
echo "reload the proxy to apply: scripts/render-config.sh --reload" >&2
