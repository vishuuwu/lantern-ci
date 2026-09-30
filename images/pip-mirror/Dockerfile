# lantern-pip-mirror: a pull-through, caching PyPI index (devpi-server:
# https://devpi.net, the standard devpi/pull-through tool for Python).
# No official devpi-server Docker image is published, so this pins the
# package itself on top of the official python:3.12-slim base, the same
# "build from a pinned Dockerfile" approach as images/runner.
FROM python:3.12-slim
ARG DEVPI_SERVER_VERSION=6.20.3
# A fixed, documented uid (alongside verdaccio's own fixed 10001) so the
# installer can chown the bind-mounted data dir once, at install time,
# without needing to introspect the image.
RUN pip install --no-cache-dir "devpi-server==${DEVPI_SERVER_VERSION}" \
	&& useradd --create-home --home-dir /data --uid 10002 --user-group devpi
COPY entrypoint.sh /usr/local/bin/lantern-pip-mirror-entrypoint
RUN chmod +x /usr/local/bin/lantern-pip-mirror-entrypoint
USER devpi
WORKDIR /data
VOLUME /data
EXPOSE 3141
ENTRYPOINT ["/usr/local/bin/lantern-pip-mirror-entrypoint"]
