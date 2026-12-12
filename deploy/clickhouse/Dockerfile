# The Community Edition's ClickHouse (ghcr.io/ciphera-net/pulse-ce-clickhouse): the pinned ClickHouse with the two
# small-server files built in, so every platform runs the same settings, including those that cannot mount a file
# (Railway). Built from this folder: docker buildx build --platform linux/amd64,linux/arm64 deploy/clickhouse
FROM clickhouse/clickhouse-server:25.8.33.6@sha256:0152dd511befe6a2c2ef53e930726179669b08116da78500b37c51c96ff5ee77
COPY config.d/small-server.xml /etc/clickhouse-server/config.d/small-server.xml
COPY users.d/small-server.xml /etc/clickhouse-server/users.d/small-server.xml
