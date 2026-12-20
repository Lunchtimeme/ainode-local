#!/usr/bin/env bash
# Initial provisioning only. Never print or replace an existing bearer key.
set -euo pipefail
root=$(cd -- "$(dirname -- "$0")/.." && pwd)
dir=${1:-"$root/data/memory-manager"}
umask 077
mkdir -p -- "$dir"
chmod 700 -- "$dir"
if [[ ! -e $dir/manager.key ]]; then
    tmp=$(mktemp "$dir/.key.XXXXXXXX")
    trap 'rm -f -- "$tmp"' EXIT
    openssl rand -hex 32 > "$tmp"
    ln -- "$tmp" "$dir/manager.key"
fi
for file in config.json run-defaults.json; do
    if [[ ! -e $dir/$file ]]; then
        cp -- "$root/examples/memory-manager/$file" "$dir/$file"
    fi
done
if [[ $# == 0 ]]; then
    mkdir -p "$root/data/llm"
    if [[ ! -e $root/data/llm/models.ini ]]; then
        cp "$root/examples/memory-manager/models.ini" "$root/data/llm/models.ini"
    fi
fi
printf 'Check backend names and measured peaks in %s/config.json before enabling.\n' "$dir"
