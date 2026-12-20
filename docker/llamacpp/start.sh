#!/bin/sh
# Prism is its own foreground service. Never write slot data into the image.
set -eu
set --
if [ "${AINODE_MEMORY_MANAGER:-0}" = 1 ]; then
    set -- --no-models-autoload --models-max 1
    sed -e '/^sleep-idle-seconds[[:space:]]*=/d' \
        -e 's|^slot-save-path[[:space:]]*=.*|slot-save-path = /slots/prism|' \
        -e 's/^cache-ram[[:space:]]*=.*/cache-ram = 0/' \
        /opt/prism/models.ini > /tmp/prism.ini
else
    mkdir -p /tmp/slots
    sed 's|^slot-save-path[[:space:]]*=.*|slot-save-path = /tmp/slots|' \
        /opt/prism/models.ini > /tmp/prism.ini
fi
exec /opt/llama/llama-server --models-preset /tmp/prism.ini "$@" \
    --port 8080 --host 0.0.0.0 --no-webui
