# Pulse Lighthouse runner.
#
# WHY THE VERSIONS BELOW ARE PINNED EXACTLY, and which ones are not:
#
#   lighthouse 13.7.0 and chrome-headless-shell 158.0.8127.107 are pinned to an
#   exact version because they ARE the measurement instrument. A floating
#   Lighthouse or Chromium silently re-prices the score of an unchanged page,
#   and stored history spanning that change looks like a real regression. This
#   is the same defect the rebuild exists to fix at the data layer: PSI returned
#   lighthouseVersion for five months and nothing recorded it, so scores span
#   Lighthouse majors with no way to tell where.
#
#   The pin follows what PSI serves, because customers compare our score with
#   Google's. 14-08-2026: 13.4.1 (PSI's version that day, so the cutover from
#   PSI to self-hosted changed the SAMPLING METHOD, single run -> median of
#   three, without also changing the scoring engine). 21-11-2026: 13.6.0 on
#   HeadlessChrome 157.0.8103.38, read off PSI's own reports (every one of 20
#   that day). Measured before the move: on the same machine and page, 13.4.1
#   simulated a mobile LCP 3 to 5 s after its FCP where 13.6.0 and PSI put both
#   at the first paint (ciphera.net 70-78 vs 95-100), which left mobile scores
#   6 to 47 points under Google's on 8 of 10 monitored sites
#   (an internal note).
#   12-12-2026: 13.7.0 on HeadlessChrome 158.0.8127.107, what PSI has served
#   since 08-12, moved together with the runner's calibration (run-settings.mjs)
#   as one chart event (an internal note
#   calibration-plan.md).
#   Re-pin when PSI moves: read lighthouseVersion and environment.hostUserAgent
#   from a PSI report, and use the chrome-headless-shell build of that exact
#   Chrome version (Chrome for Testing publishes it).
#
#   node:22-slim is tag-pinned rather than digest-pinned, matching this repo's
#   own Dockerfile convention. Node orchestrates the run; it does not measure
#   it — the page's metrics come from Chrome. Debian, not Alpine, because
#   chrome-headless-shell is glibc-linked and will not run against musl.
#
# ⚠️ Bumping either pinned version is a CHART EVENT, not a routine dependency
# update. The trend chart draws a provenance boundary at each change of
# instrument, and pagespeed_checks.lighthouse_version is what makes that
# boundary drawable. Bump deliberately, and say so in the release notes.
#
# 🔑 TWO ARCHITECTURES (10-12-2026). The stages below pick the browser by
#   TARGETARCH, and everything after them is shared. Cloud builds this file
#   for linux/amd64 only, and its image is the one described above: the amd64
#   stage is, instruction for instruction, the final stage this file had
#   before. The Community Edition's release builds linux/arm64 as well, and
#   Chrome for Testing publishes no Linux build for arm64. So an arm64 build
#   installs Debian's chromium-headless-shell package instead: Chromium's
#   headless shell, which chrome-headless-shell is too, built by Debian for
#   arm64 from the base image's own Debian release and its security archive,
#   and signed like every other package in this image. It is not pinned:
#   Debian's mirrors keep only its newest build, so a pinned version would
#   stop the build at Debian's next security update, and each arm64 build
#   takes the current one. CHROME_VERSION stays unset there, so /healthz
#   reports null rather than a version that is not running; `"$CHROME_PATH"
#   --version` prints the real one. No arm64 image is a measurement
#   instrument: the Community Edition's page speed checks are a paid feature,
#   and it runs this image for the site picture, the page captures and the
#   install check only.

ARG CHROME_VERSION=158.0.8127.107

# ---------------------------------------------------------------------------
# Stage 1 — production node_modules, without the npm cache or dev tree
# ---------------------------------------------------------------------------
FROM node:22-slim AS deps
WORKDIR /app
COPY package.json package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund

# ---------------------------------------------------------------------------
# Stage 2 — the pinned browser
# ---------------------------------------------------------------------------
FROM node:22-slim AS chrome
ARG CHROME_VERSION
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates unzip curl \
    && rm -rf /var/lib/apt/lists/*
# @puppeteer/browsers is itself pinned: an unpinned installer is free to change
# the on-disk layout that the CHROME_PATH below depends on.
RUN npx --yes @puppeteer/browsers@3.2.0 install "chrome-headless-shell@${CHROME_VERSION}" --path /opt/chrome \
    && test -x "/opt/chrome/chrome-headless-shell/linux-${CHROME_VERSION}/chrome-headless-shell-linux64/chrome-headless-shell"

# ---------------------------------------------------------------------------
# Stage 3, amd64: the runtime around the pinned chrome-headless-shell
# ---------------------------------------------------------------------------
FROM node:22-slim AS runtime-amd64
ARG CHROME_VERSION
# ⚠️ `linux-<version>`, NOT `linux64-<version>`. @puppeteer/browsers names the
# VERSION directory with the platform's short name and the ARCHIVE directory
# with the long one, so the path mixes both: linux-158.0.8127.107/
# chrome-headless-shell-linux64/. Guessing symmetrically here cost a build —
# and the `test -x` in the chrome stage is what caught it at build time rather
# than letting an image ship whose browser path was wrong, which would have
# surfaced as every check failing with an opaque launch error.
# Reported by /healthz, so the version that actually runs can be read off the pod (18-11-2026: the
# scan runner is built from this file with a current Chrome, runner/SCAN_CHROME_VERSION).
ENV CHROME_VERSION="${CHROME_VERSION}"
ENV CHROME_PATH="/opt/chrome/chrome-headless-shell/linux-${CHROME_VERSION}/chrome-headless-shell-linux64/chrome-headless-shell"
ENV NODE_ENV=production
ENV PORT=8086

# Chromium's runtime shared-library set. These are not optional extras: a
# missing one fails at browser launch with a bare "exited unexpectedly", which
# reads like a Lighthouse fault rather than a packaging one.
#
# The fonts (R92, 10-12-2026): with fonts-liberation alone, a page in Chinese,
# Japanese, Korean, Arabic, Hindi, Hebrew or Thai drew its lines as boxes in a
# site's picture, a scan and a speed check. fonts-noto-core (42 MB) carries the
# Noto fonts of Arabic, Devanagari, Hebrew, Thai and most other scripts;
# fonts-wqy-zenhei (16 MB) covers Chinese, Japanese and Korean in one font, the
# smallest set that covers them (fonts-noto-cjk would add 91 MB for the Japanese
# and Korean forms of shared characters). fontconfig is for the guard below.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        fontconfig \
        fonts-liberation \
        fonts-noto-core \
        fonts-wqy-zenhei \
        libasound2 \
        libatk-bridge2.0-0 \
        libatk1.0-0 \
        libc6 \
        libcairo2 \
        libcups2 \
        libdbus-1-3 \
        libdrm2 \
        libexpat1 \
        libgbm1 \
        libglib2.0-0 \
        libnspr4 \
        libnss3 \
        libpango-1.0-0 \
        libx11-6 \
        libxcb1 \
        libxcomposite1 \
        libxdamage1 \
        libxext6 \
        libxfixes3 \
        libxkbcommon0 \
        libxrandr2 \
        tini \
    && rm -rf /var/lib/apt/lists/*

# 🔴 BUILD-TIME GUARD, as the CHROME_PATH `test -x` and the import graph below:
# fontconfig, which Chrome asks for a font for each character, must find one for
# every script the pictures met as boxes. A font package dropped from the list
# above fails the BUILD here instead of drawing boxes in production.
RUN for lang in zh-cn zh-tw ja ko ar hi he th; do \
      fc-list ":lang=${lang}" family | grep -q . \
        || { echo "NO FONT FOR ${lang}: its pages would draw as boxes"; exit 1; }; \
    done

WORKDIR /app

COPY --from=chrome --chown=node:node /opt/chrome /opt/chrome

# ---------------------------------------------------------------------------
# Stage 3, arm64: the runtime around Debian's chromium-headless-shell
# ---------------------------------------------------------------------------
FROM node:22-slim AS runtime-arm64
# The binary itself. /usr/bin/chromium-headless-shell is a two-line script
# that runs it without exec, so every Chrome would sit below a shell.
ENV CHROME_PATH="/usr/lib/chromium/chromium-headless-shell"
ENV NODE_ENV=production
ENV PORT=8086

# The package's Depends name the libraries Debian's build links against, so
# the hand-kept amd64 list is not repeated here. `--version` runs the browser
# once: a missing library fails the build instead of the first job. The fonts
# and fontconfig are the amd64 stage's (R92, its comment says why).
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates \
        chromium-headless-shell \
        fontconfig \
        fonts-liberation \
        fonts-noto-core \
        fonts-wqy-zenhei \
        tini \
    && rm -rf /var/lib/apt/lists/* \
    && "$CHROME_PATH" --version

# 🔴 BUILD-TIME GUARD, the amd64 stage's: a font for every script the pictures
# met as boxes, or the build fails.
RUN for lang in zh-cn zh-tw ja ko ar hi he th; do \
      fc-list ":lang=${lang}" family | grep -q . \
        || { echo "NO FONT FOR ${lang}: its pages would draw as boxes"; exit 1; }; \
    done

WORKDIR /app

# ---------------------------------------------------------------------------
# Final: the runner itself, the same on both architectures
# ---------------------------------------------------------------------------
FROM runtime-${TARGETARCH}
# No ARG here. A stage started from another stage inherits its build
# arguments, so an amd64 build gives the image this file gave before, layer
# for layer (measured 10-12-2026: the same image ID from the same cache).
# Declaring CHROME_VERSION again would add a history entry and change the
# cache key of every RUN below.
COPY --from=deps --chown=node:node /app/node_modules ./node_modules
# 🔴 EVERY .mjs, NOT A NAMED LIST. This line used to read
# `COPY package.json server.mjs ./`, so the moment server.mjs grew an import of a
# sibling module the image shipped WITHOUT it: the build stayed green, the push
# stayed green, and the container crash-looped on
# `ERR_MODULE_NOT_FOUND: Cannot find module '/app/budget.mjs'`. Caught on staging
# 15-08-2026 — the same defect class as the four operator binaries built and
# never COPIED that this repo's check-image-binaries.sh exists for.
#
# The test files are removed rather than excluded, so adding a new module is one
# edit (create the file) instead of two (create it, remember this line).
COPY --chown=node:node package.json *.mjs ./
RUN rm -f /app/*.test.mjs
COPY --chown=node:node scripts ./scripts

# 🔴 BUILD-TIME GUARD, in the spirit of the CHROME_PATH `test -x` above: resolve
# every relative import reachable from server.mjs and fail the BUILD if one is
# missing. A missing module is otherwise invisible until the container starts,
# which — for an image that is deployed by CI and only then rolled — means the
# first thing that notices is a CrashLoopBackOff in a cluster.
RUN node -e " \
  const fs=require('fs'),path=require('path'); \
  const seen=new Set(); const missing=[]; \
  const walk=(f)=>{ \
    if(seen.has(f))return; seen.add(f); \
    const src=fs.readFileSync(f,'utf8'); \
    for(const m of src.matchAll(/^\s*import[^'\"]*['\"](\.[^'\"]+)['\"]/gm)){ \
      const dep=path.resolve(path.dirname(f),m[1]); \
      if(!fs.existsSync(dep)){ missing.push(m[1]+' (from '+path.basename(f)+')'); continue; } \
      walk(dep); \
    } \
  }; \
  walk('/app/server.mjs'); \
  walk('/app/job-child.mjs'); \
  if(missing.length){ console.error('MISSING MODULES IN IMAGE: '+missing.join(', ')); process.exit(1); } \
  console.log('import graph resolves: '+seen.size+' module(s)'); \
"

# node:22-slim ships an unprivileged `node` user at 1000:1000. The pod's
# securityContext pins runAsUser/runAsGroup to the same pair — they must be
# changed together or the read-only root filesystem locks the process out of
# its own files.
USER node

EXPOSE 8086

# 🔴 tini is PID 1 (PULSE-138, 07-10-2026). chrome-launcher kills Chrome's process
# group, and the browser's children are re-parented to PID 1 — which used to be
# Node, which never wait()s for them. They piled up as zombies: ~310 in a day,
# measured, each holding a PID until the pod's limit. tini reaps them, and forwards
# SIGTERM to node so the drain in server.mjs still runs.
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["node", "server.mjs"]
