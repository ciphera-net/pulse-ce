# Third-party notices

Pulse Community Edition is licensed under the GNU Affero General Public License v3.0 (LICENSE). It also holds, and is
built from, work that other people published under licences of their own. Their licences cover that work, and the AGPL
covers the rest. This file lists that work and where each licence can be read in full.

## Where to read the licences

In this repository:

- `backend/vendor/` holds the Go modules the server is built from, each in its own folder with its licence files.
  `backend/vendor/modules.txt` lists them with their versions.
- `frontend/package-lock.json` lists the npm packages the dashboard is built from, with their versions and licences.
  npm downloads them when the image is built, so this repository does not hold them.
- `frontend/packages/` holds the source of Facet, Ciphera's design system, and of Pulse's list of integrations. They
  are Ciphera's own work, licensed here under the AGPL-3.0.
- `frontend/THIRD-PARTY-NOTICES.md` covers code ported into the dashboard from another project.
- `backend/internal/botfilter/lists/THIRD_PARTY.md` covers the lists the bot filter is built with.
- `deploy/ipclass/README.md` covers the network list, `deploy/ipclass/prefixes.tsv`.

In the images:

- `ghcr.io/ciphera-net/pulse-ce` holds this file and LICENSE in `/app/`. Its `/app/licenses/` folder holds the licence
  text of every Go module and npm package built into it, written when the image was built, and the standard texts of
  the licences this file names.
- `ghcr.io/ciphera-net/pulse-ce-runner` keeps the npm packages it runs in `/app/node_modules/`, each with the licence
  files it ships, and Chrome's licences in `LICENSE.headless_shell`, next to the browser under `/opt/chrome/`.
- In all three images, each package of the operating system keeps its licence where that system puts it, as
  "Operating systems" below explains.

## Software with terms beyond a notice

**libvips.** The dashboard resizes pictures with sharp, which uses libvips. libvips is licensed under the GNU LGPL 3.0
or later, as are some of the libraries built into it. sharp loads it at run time as a separate shared library, from
`node_modules/@img/sharp-libvips-<platform>/lib/` under `/app/dashboard/`, and you may replace it with a build of your
own. Its source code is at https://github.com/libvips/libvips, and the scripts that build it with its libraries are at
https://github.com/lovell/sharp-libvips. `/app/licenses/npm-packages.md` lists each of those libraries with its
licence, and `/app/licenses/texts.md` holds the texts of the LGPL 3.0 and the GPL 3.0.

**Chrome.** The runner image runs chrome-headless-shell, Google's build of Chromium for automated use. Chromium's code
is licensed under a BSD-style licence and includes the code of many other projects. `LICENSE.headless_shell`, next to
the browser, holds all of their licences. On ARM servers the runner image runs Debian's chromium-headless-shell package
instead, and its licences are in `/usr/share/doc/chromium-headless-shell/copyright`.

**ClickHouse.** `ghcr.io/ciphera-net/pulse-ce-clickhouse` is the official ClickHouse image, licensed under the Apache
License 2.0 (https://github.com/ClickHouse/ClickHouse/blob/master/LICENSE), with two settings files of ours added.

## Operating systems

The `pulse-ce` image is built on Alpine Linux, from the official Node.js image (node:22-alpine). The runner image is
built on Debian, from node:22-slim, and the ClickHouse image on Ubuntu, from the official ClickHouse image. Each
package of these systems keeps its own licence. In Alpine, `apk info --license <package>` prints it for the base
image's packages, and `/app/licenses/alpine-packages.md` lists the packages the image adds, such as bash and tini. In
Debian and Ubuntu it is in `/usr/share/doc/<package>/copyright`. Some of these packages, BusyBox and bash among them, are
licensed under the GNU GPL. Alpine (https://gitlab.alpinelinux.org/alpine/aports), Debian (https://sources.debian.org)
and Ubuntu (https://launchpad.net/ubuntu) publish their source code. For three years after we publish an image,
Ciphera gives anyone who asks the source code of the GPL-licensed packages in it, at no more than the cost of making
the copy. Write to business@ciphera.net.

Node.js, in the `pulse-ce` and runner images, is licensed under the MIT licence; its own LICENSE file
(https://github.com/nodejs/node/blob/main/LICENSE) lists the licences of the code it includes. Go's standard library
and runtime, compiled into the server, are licensed under a BSD-style licence, whose text is in
`/app/licenses/texts.md`.

## Fonts

The dashboard's text is set in Geist (Copyright 2024 The Geist Project Authors, https://github.com/vercel/geist-font)
and JetBrains Mono (Copyright 2020 The JetBrains Mono Project Authors, https://github.com/JetBrains/JetBrainsMono).
Both are licensed under the SIL Open Font License 1.1, reproduced at the end of this file. The image build downloads
them from Google Fonts, and your server then serves them itself. `frontend/public/assets/pulse/fonts/` holds one more
copy of Geist.

## Data

**DB-IP.** The image includes DB-IP's IP to City Lite database, licensed under the Creative Commons Attribution 4.0
International licence (https://creativecommons.org/licenses/by/4.0/): IP Geolocation by DB-IP (https://db-ip.com).
Each image holds the copy of the month it was built in, and `/app/geoip/dbip-month` names that month.

**GeoNames.** To name the regions and cities of history imported from other tools, the image includes GeoNames' lists
of cities and regions and an extract of its English place names in `/app/geonames/`, licensed under the Creative
Commons Attribution 4.0 International licence (https://creativecommons.org/licenses/by/4.0/): GeoNames
(https://www.geonames.org).

**The network list.** The bot filter tells data centres from other networks with a list of address ranges. The list
is built from the ranges that providers publish themselves and from X4BNet's lists_vpn
(https://github.com/X4BNet/lists_vpn), licensed under the MIT licence, Copyright (c) 2026 X4B (Mathew Heard). Part of
X4BNet's data comes from IPLocate.io under the Creative Commons Attribution-ShareAlike 4.0 International licence
(https://creativecommons.org/licenses/by-sa/4.0/): IP address data powered by IPLocate.io (https://www.iplocate.io).
The list as built is shared under that licence too. Each release carries the list that was current when it was made,
in `deploy/ipclass/` and in the image's `/app/ipclass/`.

**The bot filter's other lists.** The list of crawlers comes from crawler-user-agents (MIT licence), the list of
referrer spam from Matomo's referrer-spam-list (public domain), and the table of time zones from the IANA time zone
database (public domain). `backend/internal/botfilter/lists/THIRD_PARTY.md` has the details.

**The world map.** The map of visitors' countries is drawn from visionscarto-world-atlas
(https://github.com/Fil/visionscarto-world-atlas, BSD-3-Clause licence), a simplified copy of Natural Earth's vector
data (https://www.naturalearthdata.com), which is in the public domain.

**Browser data.** The build uses caniuse-lite, the browser support data of caniuse.com by Alexis Deveria, licensed
under the Creative Commons Attribution 4.0 International licence.

## Pictures

- Country flags: country-flag-icons (https://github.com/catamphetamine/country-flag-icons), MIT licence, Copyright (c)
  2020 @catamphetamine.
- Browser logos: browser-logos (https://github.com/alrra/browser-logos), MIT licence, Copyright (c) Cătălin Mariș.
- Operating system logos: operating-system-logos (https://github.com/ngeenx/operating-system-logos), MIT licence,
  Copyright (c) 2019 Yıldıray Eyüp Erdoğan.
- Brand marks, in `frontend/public/assets/pulse/icons/brands/` and in the list of integrations: drawn from Simple Icons
  (https://simpleicons.org), whose drawings are dedicated to the public domain under CC0 1.0.
- Avatars: drawn by DiceBear (https://www.dicebear.com, MIT licence) in the Open Peeps style by Pablo Stanley
  (https://www.openpeeps.com), which is dedicated to the public domain under CC0 1.0.

## Trademarks

The pictures above, and the logos in `frontend/public/assets/pulse/connect/` and
`frontend/public/assets/website/blog/tools/`, show the names and logos of other companies' products, which are their
owners' trademarks. Pulse shows them to name those products, such as the browser a visit came from, and showing them
does not mean their owners endorse Pulse. TRADEMARK.md covers the Pulse and Ciphera names and logos.

## The MIT licence

The work above that names the MIT licence is covered by these terms, with the copyright line given for it:

```text
Permission is hereby granted, free of charge, to any person obtaining a copy of this software and
associated documentation files (the "Software"), to deal in the Software without restriction, including
without limitation the rights to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is furnished to do so, subject to the
following conditions:

The above copyright notice and this permission notice shall be included in all copies or substantial
portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING BUT NOT
LIMITED TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO
EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY, WHETHER
IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE
USE OR OTHER DEALINGS IN THE SOFTWARE.
```

## SIL Open Font License 1.1

Geist and JetBrains Mono are covered by these terms, with the copyright lines given for them under "Fonts":

```text
-----------------------------------------------------------
SIL OPEN FONT LICENSE Version 1.1 - 26 February 2007
-----------------------------------------------------------

PREAMBLE
The goals of the Open Font License (OFL) are to stimulate worldwide
development of collaborative font projects, to support the font creation
efforts of academic and linguistic communities, and to provide a free and
open framework in which fonts may be shared and improved in partnership
with others.

The OFL allows the licensed fonts to be used, studied, modified and
redistributed freely as long as they are not sold by themselves. The
fonts, including any derivative works, can be bundled, embedded, 
redistributed and/or sold with any software provided that any reserved
names are not used by derivative works. The fonts and derivatives,
however, cannot be released under any other type of license. The
requirement for fonts to remain under this license does not apply
to any document created using the fonts or their derivatives.

DEFINITIONS
"Font Software" refers to the set of files released by the Copyright
Holder(s) under this license and clearly marked as such. This may
include source files, build scripts and documentation.

"Reserved Font Name" refers to any names specified as such after the
copyright statement(s).

"Original Version" refers to the collection of Font Software components as
distributed by the Copyright Holder(s).

"Modified Version" refers to any derivative made by adding to, deleting,
or substituting -- in part or in whole -- any of the components of the
Original Version, by changing formats or by porting the Font Software to a
new environment.

"Author" refers to any designer, engineer, programmer, technical
writer or other person who contributed to the Font Software.

PERMISSION & CONDITIONS
Permission is hereby granted, free of charge, to any person obtaining
a copy of the Font Software, to use, study, copy, merge, embed, modify,
redistribute, and sell modified and unmodified copies of the Font
Software, subject to the following conditions:

1) Neither the Font Software nor any of its individual components,
in Original or Modified Versions, may be sold by itself.

2) Original or Modified Versions of the Font Software may be bundled,
redistributed and/or sold with any software, provided that each copy
contains the above copyright notice and this license. These can be
included either as stand-alone text files, human-readable headers or
in the appropriate machine-readable metadata fields within text or
binary files as long as those fields can be easily viewed by the user.

3) No Modified Version of the Font Software may use the Reserved Font
Name(s) unless explicit written permission is granted by the corresponding
Copyright Holder. This restriction only applies to the primary font name as
presented to the users.

4) The name(s) of the Copyright Holder(s) or the Author(s) of the Font
Software shall not be used to promote, endorse or advertise any
Modified Version, except to acknowledge the contribution(s) of the
Copyright Holder(s) and the Author(s) or with their explicit written
permission.

5) The Font Software, modified or unmodified, in part or in whole,
must be distributed entirely under this license, and must not be
distributed under any other license. The requirement for fonts to
remain under this license does not apply to any document created
using the Font Software.

TERMINATION
This license becomes null and void if any of the above conditions are
not met.

DISCLAIMER
THE FONT SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND,
EXPRESS OR IMPLIED, INCLUDING BUT NOT LIMITED TO ANY WARRANTIES OF
MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT
OF COPYRIGHT, PATENT, TRADEMARK, OR OTHER RIGHT. IN NO EVENT SHALL THE
COPYRIGHT HOLDER BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER LIABILITY,
INCLUDING ANY GENERAL, SPECIAL, INDIRECT, INCIDENTAL, OR CONSEQUENTIAL
DAMAGES, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING
FROM, OUT OF THE USE OR INABILITY TO USE THE FONT SOFTWARE OR FROM
OTHER DEALINGS IN THE FONT SOFTWARE.
```
