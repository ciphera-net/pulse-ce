<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://cdn.ciphera.net/pulse/ce/readme/r1/ce-lockup-dark.png">
    <img src="https://cdn.ciphera.net/pulse/ce/readme/r1/ce-lockup-light.png" width="300" alt="Pulse Community Edition">
  </picture>
</p>

<p align="center"><b>Web analytics that sets no cookies, on your own server.</b></p>

<p align="center">
  <a href="https://pulse.ciphera.net/self-hosted">Website</a>
  ·
  <a href="https://docs.ciphera.net/pulse/self-hosting">Docs</a>
  ·
  <a href="https://github.com/ciphera-net/pulse-ce/discussions">Discussions</a>
  ·
  <a href="https://discord.gg/XRSkHCDD4x">Discord</a>
  ·
  <a href="https://pulse.ciphera.net">Pulse Cloud</a>
</p>

<p align="center">
  <a href="LICENSE"><img src="https://img.shields.io/badge/licence-AGPL--3.0-FD5E0F?style=flat-square" alt="Licence: AGPL-3.0"></a>
  <a href="https://github.com/ciphera-net/pulse-ce/releases/latest"><img src="https://img.shields.io/badge/release-1.0.0-FD5E0F?style=flat-square" alt="Latest release"></a>
  <a href="https://discord.gg/XRSkHCDD4x"><img src="https://img.shields.io/badge/Discord-join-5865F2?style=flat-square&logo=discord&logoColor=white" alt="Discord"></a>
</p>

<p align="center">
  <img src="https://cdn.ciphera.net/pulse/ce/readme/r1/ce-hero.png" alt="The Pulse dashboard: unique visitors over 30 days, with pageviews, pages per visit, bounce rate, visit duration, and the top referrers and pages">
</p>

Pulse is web analytics that sets no cookies. This repository holds Pulse Community Edition, the version of Pulse
Analytics you run on your own server. Its code is published under the GNU Affero General Public License v3.0.

## What you get

- **All of Pulse's analytics.** The Community Edition has every chart and report, with no limit on sites, events or
  people.
- **Funnels and journeys.** See the steps visitors take and where they leave.
- **Real time.** Watch who is on your site right now and what they read.
- **Imports.** Bring your history over from Plausible, Umami, Matomo, Fathom and Simple Analytics.
- **API, CLI and MCP.** Read your numbers from your own code, the terminal or an AI assistant.
- **Teams.** Invite people as admins or members, and protect accounts with two-step codes and passkeys.
- **No cookies.** Pulse recognises a visitor for one day only and sets no cookies.

## Install

You need a server with Docker Engine and its compose plugin, ports 80 and 443 open, and a domain name whose DNS
points at the server. The server needs 1 CPU and 2 GB of memory for a site of up to about 1,000 pageviews a day, and
2 CPUs and 4 GB for up to about 10,000 a day. At that size the 12-month view takes about half a minute the first time
it opens.

```bash
git clone https://github.com/ciphera-net/pulse-ce.git
cd pulse-ce/deploy
./setup.sh
```

setup.sh asks for the domain and for an email address for the HTTPS certificate, saves your settings in .env and
starts Pulse. When it is up, open the address setup.sh prints to create the first account.

Keep a copy of SECRET_KEY somewhere safe: the server derives its keys from it, and a different one signs everyone out
and makes stored two-step codes and connected imports unreadable.

The [self-hosting docs](https://docs.ciphera.net/pulse/self-hosting) describe every setting, backups and upgrades.

## Pulse Cloud or your own server

|  | Pulse Cloud | Community Edition |
|---|---|---|
| Where it runs | Hosted by Ciphera | Your own server |
| Price | A free plan and paid plans | Free |
| Analytics | Everything above | Everything above |
| AI analyst, monitoring, Search Console and Bing, email reports | Yes | No |
| Updates | As soon as they are ready | The first Monday of each month, and security fixes at once |
| Support | By email | GitHub Discussions and Discord |

## Update

A new release comes out on the first Monday of each month, and a security fix comes out as soon as it is ready. To
update, run these in the deploy folder:

```bash
git pull
docker compose pull
docker compose up -d
```

The server updates its databases when it starts. The dashboard's What's new panel tells its admins when a newer
version is out.

## Accounts

The first account is the server's admin. Everyone else joins a team through an invite link. Pulse sends no email, so
when someone forgets their password, the server's admin resets it.

## Signed images

Each release's images are signed with the key in cosign.pub. To check one:

```bash
cosign verify --key cosign.pub --insecure-ignore-tlog=true ghcr.io/ciphera-net/pulse-ce:1.0.0
```

The signatures are not in a public transparency log, so the check needs `--insecure-ignore-tlog=true` and rests on
cosign.pub from this repository.

## The daily check-in

Once a day, a Pulse server sends Ciphera two things: its version number and a random install
ID, which the server makes the first time it starts. Ciphera keeps one record per install per day, deletes each after
400 days, and keeps no address of the server. The reply names the newest version, and the dashboard tells the
server's admins when an update is out and whether it fixes a security issue. Set PULSE_TELEMETRY=off to turn the
check-in off; the server then sends nothing and shows no update notice.

## Help

Ask questions and report bugs in this repository's Discussions and issues, or in the self-hosting channel on
[Ciphera's Discord](https://discord.gg/XRSkHCDD4x). Please include the version you run and the server's log lines
around the problem. Report a security problem by email instead, as SECURITY.md says.

## Licence

Pulse Community Edition is licensed under the GNU Affero General Public License v3.0 (LICENSE). If you run a changed
version as a service for other people, the licence asks you to offer them its source. The Pulse and Ciphera names
and logos are covered by TRADEMARK.md, and contributions by CONTRIBUTING.md.

The image includes DB-IP's IP to City Lite database, licensed under CC BY 4.0: IP geolocation by DB-IP
(https://db-ip.com). THIRD-PARTY-NOTICES.md lists the other work Pulse includes.
