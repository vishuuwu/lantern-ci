#!/bin/sh
# lantern-pip-mirror-entrypoint: init the devpi server state on first run,
# then serve. root/pypi is created by devpi-init as a mirror index of the
# real PyPI; devpi-server proxies and caches release files under it
# (pull-through: nothing here requires publishing).
set -eu
SERVERDIR=${DEVPI_SERVERDIR:-/data}
if [ ! -e "$SERVERDIR/.serverversion" ]; then
	devpi-init --serverdir "$SERVERDIR"
fi
# request-timeout raised from devpi's default 5s: the upstream PyPI fetch
# (fetching a project's full release list) can take longer than that under
# host load, and a too-short timeout falsely serves an empty "stale" project
# list instead of the real one.
exec devpi-server --serverdir "$SERVERDIR" --host 0.0.0.0 --port 3141 --request-timeout 30
