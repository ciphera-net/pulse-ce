#!/bin/sh
# Sets up the Community Edition on one server with Docker (an internal note
# §20, item 6): asks the domain and an email for the HTTPS certificate, writes .env with a generated SECRET_KEY,
# database passwords and setup code, prints the daily check-in notice, starts compose.yml and prints the address that
# creates the first account. Run it from the folder that holds compose.yml. With PULSE_DOMAIN and ACME_EMAIL already
# set it asks nothing. A second run keeps the existing .env and only starts the stack again: the generated values are
# set once (SECRET_KEY can never change afterwards).
#
# The setup code (review F1, an internal note): the server's name is public
# once its certificate is issued, so only the address printed at the end, <PUBLIC_URL>/login?code=<SETUP_CODE>, can
# create the first account (the server's admin). The server also logs it while it has no account.
# 🔴 Every sentence a person reads here is public wording; change it only through a ruling.
set -eu
cd "$(dirname "$0")"

say() { printf '%s\n' "$*"; }
stop() { printf 'pulse setup: %s\n' "$*" >&2; exit 1; }

command -v docker >/dev/null 2>&1 || stop "Docker is not installed. Install Docker Engine with the compose plugin, then run this again."
docker compose version >/dev/null 2>&1 || stop "Docker's compose plugin is missing. Install it, then run this again."

# A random value of 64 hex characters: safe inside a database address, with no character a shell or URL treats specially.
random_hex() { od -An -N32 -tx1 /dev/urandom | tr -d ' \n'; }
# The setup code: 32 hex characters (128 random bits), short enough to read in an address.
random_code() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }

if [ ! -f .env ]; then
  domain=${PULSE_DOMAIN:-}
  email=${ACME_EMAIL:-}
  if [ -z "$domain" ]; then
    printf 'The domain Pulse will run on (for example analytics.example.com): '
    read -r domain
  fi
  domain=$(printf '%s' "$domain" | sed -e 's|^https\{0,1\}://||' -e 's|/.*$||' | tr 'A-Z' 'a-z')
  printf '%s' "$domain" | grep -Eq '^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$' ||
    stop "\"$domain\" is not a domain name such as analytics.example.com."
  if [ -z "$email" ]; then
    printf 'An email address for the HTTPS certificate: '
    read -r email
  fi
  printf '%s' "$email" | grep -Eq '^[^@ ]+@[^@ ]+\.[^@ ]+$' || stop "\"$email\" is not an email address."

  umask 077
  cat > .env <<EOF
# Written by setup.sh. Keep a copy of SECRET_KEY somewhere safe: the server derives its keys from it, and a different
# one signs everyone out and makes stored two-step codes and connected imports unreadable.
PUBLIC_URL=https://$domain
PULSE_DOMAIN=$domain
ACME_EMAIL=$email
SECRET_KEY=$(random_hex)
POSTGRES_PASSWORD=$(random_hex)
CLICKHOUSE_PASSWORD=$(random_hex)
SETUP_CODE=$(random_code)
EOF
  # The page pictures and the install check run in a browser container, built for x86_64 and arm64 servers.
  case "$(uname -m)" in
    x86_64 | aarch64 | arm64)
      cat >> .env <<EOF
COMPOSE_PROFILES=browser
LIGHTHOUSE_RUNNER_URL=http://pulse-runner:8086
LIGHTHOUSE_RUNNER_TOKEN=$(random_hex)
PICTURE_RUNNER_URL=http://pulse-runner-picture:8086
PICTURE_RUNNER_TOKEN=$(random_hex)
EOF
      ;;
  esac
  say "Your settings are saved in .env."
fi
# An .env written before the setup code existed gets one, so the address below carries it.
grep -q '^SETUP_CODE=' .env || printf 'SETUP_CODE=%s\n' "$(random_code)" >> .env

say ""
say "Once a day, this server tells Ciphera its version and a random install ID. We use it to count installs, and your"
say "dashboard uses the reply to tell you when a new version is out. Nothing about your sites or their visitors is sent."
say "To turn it off, set PULSE_TELEMETRY=off."
say ""

docker compose up -d

public_url=$(sed -n 's/^PUBLIC_URL=//p' .env)
public_url=${public_url%/}
code=$(sed -n 's/^SETUP_CODE=//p' .env)
say ""
say "Pulse is starting. In a few minutes, open this address to create the first account:"
say ""
say "  $public_url/login?code=$code"
say ""
say "Only this address can create it, so keep it to yourself until you have."
