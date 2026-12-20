#!/usr/bin/env bash
# ==============================================================================
# manager-render.sh - offline regression test for memory-manager vhost routing
# ==============================================================================
# Runs scripts/render-config.sh with synthetic .env files and temporary output
# directories. It never reads the real .env or writes data/reverseproxy.
# ==============================================================================
set -euo pipefail

ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
RENDER="$ROOT/scripts/render-config.sh"
TEMPLATES="$ROOT/examples/reverseproxy"

fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { printf 'ok - %s\n' "$*"; }

command -v envsubst >/dev/null 2>&1 || {
    echo "envsubst is required to run this test" >&2
    exit 1
}

tmp=$(mktemp -d "${TMPDIR:-/tmp}/ainode-manager-render.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

write_env() {
    local file=$1 profiles=$2
    cat > "$file" <<EOF
AINODE_PREFIX=testprefix
AINODE_LAN_DOMAIN=test.local
COMPOSE_PROFILES=$profiles
STRATA_API_KEY=test-strata-token
EOF
}

run_render() {
    local env_file=$1 out=$2 log=$3
    mkdir -p "$out"
    env -i \
        PATH="$PATH" \
        HOME="$tmp" \
        TMPDIR="$tmp" \
        LC_ALL=C \
        AINODE_ENV_FILE="$env_file" \
        AINODE_TEMPLATE_DIR="$TEMPLATES" \
        AINODE_VHOST_DIR="$out" \
        AINODE_HTPASSWD="$tmp/no-such-htpasswd" \
        bash "$RENDER" >"$log.stdout" 2>"$log.stderr" || {
            cat "$log.stderr" >&2
            fail "render-config.sh failed for $env_file"
        }
}

count_literal() {
    local file=$1 needle=$2 n
    n=$(grep -Fc -- "$needle" "$file" 2>/dev/null || true)
    printf '%s' "${n:-0}"
}

assert_count() {
    local expected=$1 actual=$2 message=$3
    [ "$expected" = "$actual" ] || fail "$message (expected $expected, got $actual)"
}

assert_absent() {
    local file=$1 needle=$2
    if grep -Fq -- "$needle" "$file"; then
        fail "unexpected '$needle' in $(basename -- "$file")"
    fi
}

env_off="$tmp/env-off"
env_on="$tmp/env-on"
env_partial="$tmp/env-partial"
env_prism="$tmp/env-prism"
write_env "$env_off" "ollama,prism,openwebui,comfyui,strata"
write_env "$env_on" "ollama,prism,openwebui,comfyui,strata,memory-manager"
write_env "$env_partial" "ollama,memory-manager"
write_env "$env_prism" "prism"

out_off="$tmp/out-off"
out_on="$tmp/out-on"
out_partial="$tmp/out-partial"
out_prism="$tmp/out-prism"

run_render "$env_off" "$out_off" "$tmp/off"
run_render "$env_on" "$out_on" "$tmp/on"
write_env "$tmp/env-llm" "llm,openwebui,comfyui,strata,memory-manager"
run_render "$tmp/env-llm" "$tmp/out-llm" "$tmp/llm"
diff -qr "$out_on" "$tmp/out-llm"
run_render "$env_partial" "$out_partial" "$tmp/partial"
run_render "$env_prism" "$out_prism" "$tmp/prism"

# Without memory-manager the rendered upstreams match the direct services.
assert_count 2 "$(count_literal "$out_off/10ollama" 'set $ainode_host "testprefix-ollama";')" "direct Ollama host"
assert_count 2 "$(count_literal "$out_off/10ollama" 'proxy_pass http://$ainode_host:11434/')" "direct Ollama port"
assert_count 1 "$(count_literal "$out_off/20bonsai" 'set $ainode_upstream "http://testprefix-prism:8080";')" "direct Prism upstream"
assert_count 2 "$(count_literal "$out_off/50comfyui" 'set $ainode_upstream "http://testprefix-comfyui:8188";')" "direct ComfyUI upstream"
assert_count 1 "$(count_literal "$out_off/60strata" 'set $ainode_upstream "http://testprefix-strata:8080";')" "direct Strata upstream"
assert_count 1 "$(count_literal "$out_off/00openwebui" 'set $ainode_upstream "http://testprefix-openwebui:8080";')" "direct Open WebUI upstream"
if grep -RFq -- 'memory-manager' "$out_off"; then
    fail "memory-manager leaked into output without its profile"
fi
ok "no memory-manager profile renders direct upstreams"

# The prism profile alone enables the Bonsai vhost, independent of ollama.
assert_count 1 "$(count_literal "$out_prism/20bonsai" 'set $ainode_upstream "http://testprefix-prism:8080";')" "prism profile alone upstream"
[ ! -e "$out_prism/10ollama" ] || fail "ollama vhost rendered with only prism profile"
[ ! -e "$out_prism/50comfyui" ] || fail "comfyui vhost rendered with only prism profile"
[ ! -e "$out_prism/60strata" ] || fail "strata vhost rendered with only prism profile"
ok "prism profile independently enables only the Prism vhost"

# With memory-manager enabled the four managed backends use its host and the
# expected ports, including Strata's 18080 managed listener.
assert_count 2 "$(count_literal "$out_on/10ollama" 'set $ainode_host "testprefix-memory-manager";')" "managed Ollama host"
assert_count 2 "$(count_literal "$out_on/10ollama" 'proxy_pass http://$ainode_host:11434/')" "managed Ollama port"
assert_absent "$out_on/10ollama" 'testprefix-ollama'

assert_count 1 "$(count_literal "$out_on/20bonsai" 'set $ainode_upstream "http://testprefix-memory-manager:8080";')" "managed Prism upstream"
assert_absent "$out_on/20bonsai" 'testprefix-prism'

assert_count 2 "$(count_literal "$out_on/50comfyui" 'set $ainode_upstream "http://testprefix-memory-manager:8188";')" "managed ComfyUI upstream"
assert_absent "$out_on/50comfyui" 'testprefix-comfyui'

assert_count 1 "$(count_literal "$out_on/60strata" 'set $ainode_upstream "http://testprefix-memory-manager:18080";')" "managed Strata upstream"
assert_absent "$out_on/60strata" 'testprefix-strata'
assert_count 1 "$(count_literal "$out_on/60strata" 'proxy_set_header Authorization "Bearer test-strata-token";')" "managed Strata auth"
assert_count 1 "$(count_literal "$out_on/60strata" 'proxy_read_timeout 600;')" "managed Strata timeout"

assert_count 1 "$(count_literal "$out_on/00openwebui" 'set $ainode_upstream "http://testprefix-openwebui:8080";')" "unmanaged Open WebUI upstream"
assert_absent "$out_on/00openwebui" 'memory-manager'
ok "memory-manager profile redirects only managed backends"

# Only the four managed vhosts mention memory-manager, and no extra vhost was
# generated.
managed_files=$(grep -RFl -- 'memory-manager' "$out_on" | sed "s|^$out_on/||" | sort)
expected_managed=$(printf '%s\n' 10ollama 20bonsai 50comfyui 60strata | sort)
[ "$managed_files" = "$expected_managed" ] || {
    printf 'managed files:\n%s\nexpected:\n%s\n' "$managed_files" "$expected_managed" >&2
    fail "unexpected files reference memory-manager"
}
if find "$out_on" -maxdepth 1 -type f -printf '%f\n' | grep -Eqi 'admin|manager'; then
    fail "generated an admin or memory-manager vhost"
fi
ok "no admin vhost or extra managed routes"

# Normalize the substituted upstream host/port and queue timeout: every other byte of the
# rendered config, including paths, websockets, streaming and auth, must match
# the non-managed render.
norm="$tmp/norm"
cp -a "$out_on" "$norm"
sed -i 's/testprefix-memory-manager/testprefix-ollama/g' "$norm/10ollama"
sed -i 's/testprefix-memory-manager/testprefix-prism/g' "$norm/20bonsai"
assert_count 1 "$(count_literal "$norm/50comfyui" 'proxy_read_timeout 660;')" "managed queue timeout"
sed -i '/proxy_read_timeout 660;/d;s/testprefix-memory-manager/testprefix-comfyui/g' "$norm/50comfyui"
sed -i 's/testprefix-memory-manager:18080/testprefix-strata:8080/g' "$norm/60strata"
if diff -ru "$out_off" "$norm" > "$tmp/normalized.diff"; then
    ok "managed output is byte-identical apart from routing and queue timeout"
else
    cat "$tmp/normalized.diff" >&2
    fail "managed render changed more than upstream routing"
fi

# Disabled services stay disabled even when memory-manager is enabled.
[ -f "$out_partial/10ollama" ] || fail "enabled Ollama vhost was not rendered"
assert_count 2 "$(count_literal "$out_partial/10ollama" 'set $ainode_host "testprefix-memory-manager";')" "partial Ollama host"
for skipped in 20bonsai 50comfyui 60strata 70hindsight; do
    [ ! -e "$out_partial/$skipped" ] || fail "disabled vhost $skipped was rendered"
done
ok "disabled services are not rendered with memory-manager"

echo "all manager render tests passed"
