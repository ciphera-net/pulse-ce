# The Community Edition's one image (an internal note §20, items 1 and 7):
# the Go server and its tools built -tags community, the dashboard's community build, a month of DB-IP's free city
# database, and GeoNames' place list. Built from the pulse-ce tree, which the release export lays out as
#
#   backend/    pulse-backend's Community Edition paths (cmd/, internal/, migrations/, vendor/, go.mod)
#   frontend/   the dashboard's Community Edition paths, with its private packages as workspaces in packages/
#   deploy/     this folder
#   VERSION     the release, for the dashboard's update notice
#
#   docker buildx build -f deploy/Dockerfile --platform linux/amd64,linux/arm64 --build-arg DBIP_MONTH=2026-12 .
#
# One public port (PORT, default 8000): the server answers its own paths and passes the rest to the dashboard on
# 127.0.0.1:3000 (cmd/server/community_frontdoor.go). entrypoint.sh runs the migrations and the ClickHouse schema step,
# then both processes, and stops the container when either stops. Every FROM is pinned to its multi-arch digest.
# /app holds LICENSE, THIRD-PARTY-NOTICES.md and licenses/, the licence texts of everything built in; /app/ipclass/ the
# weekly network list the release was made with (deploy/ipclass/, written by the export), which the bot filter and the
# network classifier read in place of their embedded fallback.
#
# BOTH ARCHITECTURES WITHOUT EMULATION (plan §22, item 4 revised). Every stage that runs a program runs on the build
# machine's own platform ($BUILDPLATFORM) and makes files for the target's: Go cross-compiles, the dashboard's
# JavaScript is the same on both, sharp's native packages are installed for the target by npm's --os/--cpu/--libc,
# and the target's Alpine packages are fetched and unpacked with signatures checked, never run. The last stage only
# copies, so an amd64 build machine makes the arm64 image and the other way round (our CI's build daemon is amd64).

ARG GO_IMAGE=golang:1.26-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab
ARG NODE_IMAGE=node:22-alpine@sha256:4e5e4d771c83a7427bf92fa7706b43a3bb0e0374ff2583319a4af2e46e05e694

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS backend
WORKDIR /src
COPY backend/ .
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -mod=vendor -tags community -trimpath \
      -ldflags='-s -w' -o /out/ ./cmd/server ./cmd/migrate ./cmd/clickhouse-schema ./cmd/pulse-admin

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS dashboard
WORKDIR /src
COPY frontend/ .
# The production build's own heap setting (the dashboard repo's CI, push.yml and community.yml).
ENV NODE_OPTIONS=--max-old-space-size=1280 NEXT_TELEMETRY_DISABLED=1
# The private packages the dashboard compiles in are workspaces under packages/ (scripts/ce-export/export.mjs), so
# npm needs no registry login, and build:packages builds each one after the packages it uses, before the dashboard.
RUN npm ci --no-audit --no-fund && npm run build:packages
RUN npm run build:community
# sharp, which resizes the dashboard's pictures, is native code: the standalone output holds the build machine's copy.
# Its target copy, at the lockfile's version, replaces it there and in node_modules/, which the licence texts read.
ARG TARGETARCH
RUN set -eu; \
    cpu=$(case "$TARGETARCH" in arm64) echo arm64 ;; amd64) echo x64 ;; *) echo "unsupported $TARGETARCH" >&2; exit 1 ;; esac); \
    version=$(node -p "require('./package-lock.json').packages['node_modules/sharp'].version"); \
    mkdir /sharp-target; cd /sharp-target; echo '{"private":true}' > package.json; \
    npm install --no-save --no-audit --no-fund --os=linux --cpu="$cpu" --libc=musl "sharp@$version" >/dev/null; \
    test -d "node_modules/@img/sharp-linuxmusl-$cpu"; test -d "node_modules/@img/sharp-libvips-linuxmusl-$cpu"; \
    for dir in /src/.next/standalone/node_modules/@img /src/node_modules/@img; do \
      rm -rf "$dir"/sharp-linux* "$dir"/sharp-libvips-linux*; \
      cp -R "node_modules/@img/sharp-linuxmusl-$cpu" "node_modules/@img/sharp-libvips-linuxmusl-$cpu" "$dir/"; \
    done
# /app/licenses/: the licence text of every Go module and npm package built into the image, and the standard texts
# THIRD-PARTY-NOTICES.md names. Here because this stage holds the installed node_modules/; after the build, so the
# layers above stay cached. It stops the build when a dependency has no licence text or one off its allowed list.
COPY deploy/third-party-licenses.mjs /licenses-src/
COPY deploy/licenses/ /licenses-src/texts/
COPY backend/vendor/ /licenses-src/backend/vendor/
COPY --from=backend /usr/local/go/LICENSE /licenses-src/go-LICENSE
RUN node /licenses-src/third-party-licenses.mjs --out /licenses --go /licenses-src/backend --npm /src \
      --texts /licenses-src/texts --text "Go, its standard library and runtime (in /app/bin)=/licenses-src/go-LICENSE"

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS os-packages
# The Alpine packages the image adds to the target's base (bash for entrypoint.sh, tini, the time zones) with what they
# need and the base does not hold: fetched for the target with its own signing keys, unpacked into /rootfs, never run.
# alpine-packages.md names each with its licence, since apk's own database in the image does not list them.
ARG TARGETARCH
RUN set -eu; \
    arch=$(case "$TARGETARCH" in arm64) echo aarch64 ;; amd64) echo x86_64 ;; *) echo "unsupported $TARGETARCH" >&2; exit 1 ;; esac); \
    keys="/usr/share/apk/keys/$arch"; mkdir /pkgs /rootfs; cd /pkgs; \
    apk --arch "$arch" --keys-dir "$keys" --no-cache --update-cache fetch --recursive bash tini tzdata >/dev/null; \
    for f in *.apk; do \
      name=$(tar -xzOf "$f" .PKGINFO | sed -n 's/^pkgname = //p'); \
      if apk info -e "$name" >/dev/null 2>&1; then rm "$f"; fi; \
    done; \
    for f in *.apk; do apk extract --keys-dir "$keys" --destination /rootfs "$f" >/dev/null; done; \
    test -x /rootfs/bin/bash; test -x /rootfs/sbin/tini; test -d /rootfs/usr/share/zoneinfo; \
    { printf '# Alpine packages added to the image\n\nThe packages this image adds to its Alpine base, with their licences.'; \
      printf ' Their source is published by Alpine (https://gitlab.alpinelinux.org/alpine/aports).\n\n'; \
      for f in *.apk; do tar -xzOf "$f" .PKGINFO | awk -F' = ' '/^pkgname/{n=$2} /^pkgver/{v=$2} /^license/{l=$2} /^url/{u=$2} END{printf "- %s %s: %s (%s)\n", n, v, l, u}'; done; \
    } > /alpine-packages.md

FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS geoip
# DB-IP's free IP to City Lite database (CC BY 4.0), the month the release is built in: YYYY-MM. Unset, the current
# month, or the one before while the current is not published yet.
ARG DBIP_MONTH=
RUN set -eu; apk add --no-cache curl >/dev/null; \
    y=$(date -u +%Y); m=$(date -u +%m); m=${m#0}; \
    if [ "$m" -eq 1 ]; then prev=$(printf '%04d-12' $((y - 1))); else prev=$(printf '%04d-%02d' "$y" $((m - 1))); fi; \
    for month in ${DBIP_MONTH:-$(date -u +%Y-%m) $prev}; do \
      if curl -fsSL "https://download.db-ip.com/free/dbip-city-lite-$month.mmdb.gz" -o /tmp/dbip.mmdb.gz; then \
        gunzip -c /tmp/dbip.mmdb.gz > /dbip-city-lite.mmdb; echo "$month" > /dbip-month; break; fi; \
    done; \
    test -s /dbip-city-lite.mmdb
# GeoNames' place list (CC BY 4.0), which names the regions and cities of imported history: Plausible and Umami export
# them as ISO codes and GeoNames ids, which DB-IP's free file does not carry (internal/geoip/geonames.go). It is
# cities500.zip and admin1CodesASCII.txt as GeoNames publishes them, and the English rows of alternateNamesV2.zip for
# those cities (about 2 MB of its 205 MB). GeoNames keeps only today's copy: geonames-date names the day this one was
# downloaded, and the ARG above refreshes it with each month's release. A failed download, a short file or a row of
# the wrong shape stops the build.
RUN set -euo pipefail; mkdir /geonames /tmp/gn; cd /tmp/gn; \
    for f in cities500.zip admin1CodesASCII.txt alternateNamesV2.zip; do \
      curl -fsSL --retry 3 "https://download.geonames.org/export/dump/$f" -o "$f"; \
    done; \
    unzip -p cities500.zip cities500.txt > cities500.txt; \
    awk -F'\t' 'NF != 19 { exit 1 }' cities500.txt; test "$(wc -l < cities500.txt)" -gt 200000; \
    awk -F'\t' 'NF != 4 { exit 1 }' admin1CodesASCII.txt; test "$(wc -l < admin1CodesASCII.txt)" -gt 3000; \
    unzip -p alternateNamesV2.zip alternateNamesV2.txt \
      | awk -F'\t' 'NR == FNR { city[$1] = 1; next } NF != 10 { exit 1 } $3 == "en" && ($2 in city)' cities500.txt - \
      > alternateNamesV2-en.txt; \
    test "$(wc -l < alternateNamesV2-en.txt)" -gt 30000; \
    mv cities500.zip admin1CodesASCII.txt alternateNamesV2-en.txt /geonames/; \
    date -u +%Y-%m-%d > /geonames/geonames-date; \
    cd /; rm -rf /tmp/gn

# The target's own base. No RUN from here on: every file below is copied.
FROM ${NODE_IMAGE}
COPY --from=os-packages /rootfs/ /
WORKDIR /app
COPY --from=backend /out/ /app/bin/
COPY --from=backend /src/migrations /app/migrations
# The dashboard's own user owns its folder: Next writes its cache under .next.
COPY --from=dashboard --chown=node:node /src/.next/standalone /app/dashboard
COPY --from=dashboard --chown=node:node /src/.next/static /app/dashboard/.next/static
COPY --from=dashboard --chown=node:node /src/public /app/dashboard/public
COPY --from=geoip /dbip-city-lite.mmdb /dbip-month /app/geoip/
COPY --from=geoip /geonames/ /app/geonames/
COPY deploy/ipclass/ /app/ipclass/
COPY --from=dashboard /licenses /app/licenses
COPY --from=os-packages /alpine-packages.md /app/licenses/alpine-packages.md
COPY deploy/entrypoint.sh /app/entrypoint.sh
# The AGPL-3.0 travels with the programs it covers, and the notices with the work of others the image holds.
COPY VERSION LICENSE THIRD-PARTY-NOTICES.md /app/
ENV PATH=/app/bin:$PATH \
    NODE_ENV=production \
    PULSE_EDITION=community \
    ENV=production \
    GEOIP_DB_PATH=/app/geoip/dbip-city-lite.mmdb \
    GEONAMES_DIR=/app/geonames \
    CERBERUS_IPCLASS_ARTEFACT=/app/ipclass/prefixes.tsv
USER node
EXPOSE 8000
HEALTHCHECK --interval=30s --timeout=5s --start-period=120s --retries=3 \
  CMD wget -qO /dev/null "http://127.0.0.1:${PORT:-8000}/health" || exit 1
ENTRYPOINT ["/sbin/tini", "-g", "--", "/app/entrypoint.sh"]
