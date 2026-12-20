#!/usr/bin/env bash
# Offline: use only the CI env and a fresh key in a disposable directory.
set -euo pipefail
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
scripts/init-memory-manager.sh "$tmp/config" >/dev/null
[[ $(stat -c %a "$tmp/config/manager.key") == 600 ]]
[[ $(stat -c %a "$tmp/config") == 700 ]]
[[ -s $tmp/config/manager.key ]]
ln "$tmp/config/manager.key" "$tmp/original"
printf 'edited\n' > "$tmp/config/run-defaults.json"
scripts/init-memory-manager.sh "$tmp/config" >/dev/null
[[ $tmp/original -ef $tmp/config/manager.key ]]
grep -qx edited "$tmp/config/run-defaults.json"

env -i PATH="$PATH" HOME="$HOME" docker compose --env-file tests/compose.test.env \
    -f compose.yml -f compose.memory.yml --profile '*' config --format json > "$tmp/render.json"
python3 - "$tmp/render.json" <<'PY'
import json, sys
with open(sys.argv[1]) as f:
    cfg = json.load(f)
s = cfg['services']
m = s['memory-manager']
assert m['profiles'] == ['memory-manager'] and m['read_only']
assert set(m['networks']) == {'inference', 'ainode-internal'}
assert all(p['host_ip'] == '127.0.0.1' for p in m['ports'])
assert {p['target'] for p in m['ports']} == {8787, 18080, 19873, 19875}
assert not any('docker.sock' in v['target'] for v in m['volumes'])
assert m['logging']['driver'] == s['llm']['logging']['driver'] == 'none'
assert not s['reverseproxy']['depends_on']['memory-manager']['required']
assert s['prism']['profiles'] == ['prism']
for name in ['ollama','prism','comfyui','strata','llm']:
    assert set(s[name]['networks']) == {'inference'} and not s[name].get('ports'), name
assert s['ollama']['environment']['OLLAMA_KEEP_ALIVE'] == '-1'
assert s['strata']['environment']['STRATA_SET'].endswith('idle-unload=0')
for name in ['prism', 'llm']:
    vol = name + '-slots'
    assert cfg['volumes'][vol]['driver_opts']['type'] == 'tmpfs'
    for service in [m, s[name]]:
        assert any(v.get('source') == vol and v['target'] == '/slots/'+name for v in service['volumes'])
assert not any(v.get('source') == 'prism-slots' for v in s['ollama']['volumes'])
for key in ['OLLAMA_BASE_URL','COMFYUI_BASE_URL']:
    assert '-memory-manager:' in s['openwebui']['environment'][key]
print('ok - private key initialization and managed Compose routing')
PY

# Validate opt-in backends without fetching multi-GB GPU images or needing a GPU.
for runtime in vulkan rocm cuda; do
    env -i PATH="$PATH" HOME="$HOME" AINODE_LLM_BACKEND="$runtime" \
        docker compose --env-file tests/compose.test.env -f compose.yml -f compose.memory.yml \
        --profile '*' config --format json > "$tmp/render.json"
    python3 - "$tmp/render.json" "$runtime" <<'PY'
import json, sys
from pathlib import Path
s = json.loads(Path(sys.argv[1]).read_text())['services']
for name in ('ollama', 'prism', 'llm'):
    backend = sys.argv[2]
    service = s[name]
    target = name + '-' + backend
    assert service['build']['target'] == target and service['image'].endswith(':' + backend)
    assert ' AS ' + target + '\n' in Path('docker/llm/Dockerfile').read_text()
    devices = {d['source'] for d in service.get('devices', [])}
    if backend == 'cuda':
        assert not devices
        assert service['deploy']['resources']['reservations']['devices'][0]['driver'] == 'nvidia'
    else:
        assert devices == ({'/dev/dri', '/dev/kfd'} if backend == 'rocm' else {'/dev/dri'})
assert s['llm']['environment']['AINODE_LLM_BACKEND'] == sys.argv[2]
manager = s['memory-manager']
assert (manager['build'].get('target') == 'nvidia') == (sys.argv[2] == 'cuda')
assert manager['environment']['AINODE_LLM_BACKEND'] == sys.argv[2]
PY
done
echo 'ok - Vulkan, ROCm and experimental CUDA targets and device access'
