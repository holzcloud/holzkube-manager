<!--
SPDX-FileCopyrightText: 2026 holzcloud.ch
SPDX-License-Identifier: AGPL-3.0-only
-->
# The name and the mark

holzkube-manager is free software. Its name and its mark are the part that is not
free to take: they say who publishes a program. This page says in plain words
what you may do with them. The binding texts are
[LicenseRef-holzcloud-Brand](LICENSES/LicenseRef-holzcloud-Brand.txt) and the
additional terms in [NOTICE](NOTICE).

## What is covered

- the names holzkube-manager and holzcloud.ch
- the mark: the node cube on the wooden plank

Neither the name nor the mark is registered as a trademark. The mark is a
drawing; holzcloud.ch holds the copyright in it and publishes it under
LicenseRef-holzcloud-Brand, not under the AGPL. For the names there are the
additional terms under section 7 of the AGPL, which NOTICE states, and the
general rule that nobody may pass off their product as somebody else's.

## What you may do without asking

- Pass on unchanged copies with the name and the mark in them: the source code,
  a clone or mirror, the program, the container image, the release files, an
  unchanged build from the published source, a distribution package that changes
  no file of the program.
- Run it and show the mark while it runs.
- Run your own installation, changed or not, for your own clusters and those of
  the people you look after, as long as you do not pass it on. Where the AGPL
  obliges you to offer its users the source code, the mark may stay in it.
- Write about holzkube-manager, show it and link to it, without altering the
  mark and without suggesting that holzcloud.ch endorses you.
- Keep a fork, also a public one, to prepare changes you send back here.

Do not alter the mark itself. Scaling it evenly is fine.

## What a fork has to do

If you pass on a changed version, or offer one to others under your own name,
also as a service:

1. Replace or remove the files below.
2. Use your own name where the program names itself, and in the README and the
   documentation.

You may say truthfully that your program is "based on holzkube-manager".

Files that are only the mark (`LicenseRef-holzcloud-Brand`):

| File | What it is |
|---|---|
| `docs/brand/holzkube-mark.svg` | the mark |
| `docs/brand/banner.png` | the README banner |
| `docs/brand/social.png` | the social preview card |
| `web/public/favicon.svg` | the app icon, also shown inside the interface |
| `web/public/apple-touch-icon.png` | home-screen icon |
| `web/public/icon-192.png` | home-screen icon |
| `web/public/icon-512.png` | home-screen icon |

Screenshots with the mark in them (`AGPL-3.0-only AND LicenseRef-holzcloud-Brand`):

| File |
|---|
| `docs/screenshots/clusters.png` |
| `docs/screenshots/dashboard.png` |
| `docs/screenshots/node-hardware.png` |
| `docs/screenshots/phone.png` |
| `docs/screenshots/showcase.png` |
| `docs/screenshots/wall.png` |

## What may stay

Technical identifiers: the Go module path, the commands `holzkube-managerd` and
`holzkubectl`, environment variables, the names of systemd units and
directories, and annotation keys. Renaming them would break imports and
installations. A fork may change them and does not have to.

## Older versions

Releases up to and including v0.11.5 were published with all of their files
under the AGPL, the mark included. That stays so for those copies. The rules
above apply to later versions.

## Contact

An issue or the forum under Discussions at
<https://github.com/holzcloud/holzkube-manager>, or, for anything that has to
stay private, the advisory channel named in [SECURITY.md](SECURITY.md).
