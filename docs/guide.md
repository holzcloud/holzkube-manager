<!--
SPDX-FileCopyrightText: 2026 holzcloud.ch
SPDX-License-Identifier: AGPL-3.0-only
-->
# holzkube-manager — the guide

Everything about building, running and operating holzkube-manager, in depth.
The [README](../README.md) is the short tour; this is the manual it points to.

> [!WARNING]
> **Alpha software, under heavy development.** Any release can change or break
> features, the API, the command line and the data directory's format, without
> a deprecation period. Back up the data directory before every update.

## Build

One command produces both binaries:

```sh
task build          # builds web, then go, into bin/holzkube-managerd and bin/holzkubectl
```

The frontend is built **before** the Go compiler runs, and that ordering is a
hard dependency rather than a convention: `go:embed` reads
`internal/httpapi/dist` at compile time, so a missing or stale bundle is
compiled into the binary and looks like a frontend bug afterwards. `build:go`
depends on `build:web` in the Taskfile for exactly this reason.

Without `task`:

```sh
npm --prefix web ci      # ci, not install: builds what the lockfile pins
npm --prefix web run build
go run ./internal/thirdparty/cmd/notices   # third-party notices, see "Licence"
go build -o bin/holzkube-managerd ./cmd/holzkube-managerd
```

The command-line client is its own binary and embeds nothing, so it needs none
of the above:

```sh
go build -o bin/holzkubectl ./cmd/holzkubectl   # or: task build:cli
```

Toolchain: Go 1.27.5 (pinned in `go.mod`), Node with npm, and — for the full
task, lint and release chain — [`go-task`](https://taskfile.dev),
`golangci-lint` v2.16.0 and `goreleaser` v2.20.6.

## Run

```sh
./bin/holzkube-managerd
```

Then open <https://127.0.0.1:8443> and complete the setup wizard. The first
account is created in the browser; there is no second account. When the daemon
listens beyond loopback, the wizard also asks for a one-time token that the
daemon writes to its journal at start
(`journalctl -u holzkube-manager | grep setup_token`), so that whoever loads the
page first on a shared network does not become the operator.

### The certificate warning is expected

On first run holzkube-manager generates a long-lived self-signed certificate into the
data directory and logs its SHA-256 fingerprint:

```
level=INFO msg="TLS certificate ready" sha256_fingerprint=7B:20:0B:F1:…:F7:99 url=https://127.0.0.1:8443
```

Your browser will warn about it. **Compare the fingerprint the browser shows
against the one in the log before accepting it.** That comparison is the entire
security value of the warning; clicking through without it accepts anything.

The fingerprint is printed as colon-separated upper-case hex pairs, which is
what browsers show in their certificate dialog — so the comparison is
character-by-character with nothing to convert.

That line is `INFO` level, so `--log-level=warn` or higher suppresses it. The
same string comes out of:

```sh
openssl x509 -in "$HOLZKUBE_MANAGER_DATA_DIR/cert.pem" -noout -fingerprint -sha256
```

The certificate is generated once and reused on every later start, so the
fingerprint you accepted stays valid. It is a leaf certificate and not a
certificate authority: it cannot sign anything else.

There is no private CA and nothing is installed into your system trust store.
To use your own certificate instead, pass `--tls-cert` and `--tls-key`.

### Checking a download

Every release archive comes with two things beside it that say what it is.

**Who made it.** `checksums.txt.sig` is an SSH signature of `checksums.txt`
(namespace `holzkube-manager-release`); the public key it must match is
`RELEASE_SIGNER_KEY` in `deploy/holzkube-manager-update.sh`. The update checks
it on every run, and you can check it by hand:

```sh
echo "holzkube-manager-release $(sed -n "s/^RELEASE_SIGNER_KEY='\(.*\)'/\1/p" holzkube-manager-update.sh)" > signers
ssh-keygen -Y verify -f signers -I holzkube-manager-release -n holzkube-manager-release \
  -s checksums.txt.sig < checksums.txt
```

**Where it was built.** Releases made by the release workflow carry for each archive, its SBOM and `checksums.txt` a
signed [build provenance
attestation](https://docs.github.com/en/actions/security-for-github-actions/using-artifact-attestations):
a statement, signed through Sigstore while the release workflow ran, that names
this repository, the workflow, the commit and the GitHub-hosted runner that
built exactly these bytes. Check it with the [GitHub CLI](https://cli.github.com)
before you install:

```sh
gh attestation verify holzkube-manager_*_linux_arm64.tar.gz --repo holzcloud/holzkube-manager
```

It answers `Verification succeeded!` and names the workflow and the commit, or
it fails and the archive did not come from this repository's release workflow
-- do not install it. `gh` needs to be logged in (`gh auth login`) to fetch the
attestation; the check runs on any machine, so it can be done on a laptop before
the archive is copied to the Pi. The release workflow runs the same check on
every release it publishes, against the archive GitHub serves.

**What is in it.** Beside each archive is `<archive>.sbom.json`, a software bill
of materials in SPDX JSON: the Go modules and versions the binary was built
from, as read from the binary itself. Feed it to a scanner such as
[grype](https://github.com/anchore/grype) to ask whether a newly published
vulnerability concerns the version you run, without building anything. The npm
packages of the web interface are compiled into the binary and do not show up
there; `THIRD_PARTY_NOTICES.txt` in the archive lists them.

`checksums.txt` lists the SBOMs as well as the archives, so `sha256sum -c
--ignore-missing checksums.txt` checks whichever of them you downloaded.

### Running it as a service

On a machine that keeps holzkube-manager running -- a Raspberry Pi beside the
cluster, say -- it runs as a systemd service. Every release archive carries
the unit in `deploy/holzkube-manager.service`. From the root of the unpacked
archive:

<!-- daemon-unit-commands:begin -->
```sh
sudo useradd --system --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin holzkube-manager
sudo install -o root -g root -m 0755 holzkube-managerd /usr/local/bin/holzkube-managerd
sudo install -o root -g root -m 0644 deploy/holzkube-manager.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now holzkube-manager.service
```
<!-- daemon-unit-commands:end -->

The service runs as the system user `holzkube-manager`, keeps its data in
`/var/lib/holzkube-manager`, and listens on `127.0.0.1:8443`, the default.
`journalctl -u holzkube-manager` shows the certificate's fingerprint.

Settings go into `/etc/holzkube-manager/holzkube-managerd.env`, one
`NAME=value` line per option from [Configuration](#configuration), not into
the unit: the unit then stays the same when you take a newer one from a newer
archive. To reach it from other machines on the network, for example:

```sh
sudo install -d -o root -g root -m 0700 /etc/holzkube-manager
sudoedit /etc/holzkube-manager/holzkube-managerd.env
```

```
HOLZKUBE_MANAGER_LISTEN=0.0.0.0:8443
HOLZKUBE_MANAGER_ALLOWED_HOSTS=192.168.1.10,homeserver
```

and `sudo systemctl restart holzkube-manager.service`.

This is the layout the hourly update below replaces and restarts: the binary
at `/usr/local/bin/holzkube-managerd`, run by `holzkube-manager.service`,
answering on `https://127.0.0.1:8443` -- which `0.0.0.0:8443` does too. A
machine already running holzkube-manager under a unit of its own keeps it;
the update needs only these three things to be true of it.

### Updating itself every hour

On a machine where holzkube-manager runs as the service above, it can keep
itself up to date. Every release archive carries what that takes in `deploy/`:
the update script and its two systemd units.

**What it needs.** The update replaces `/usr/local/bin/holzkube-managerd`,
restarts `holzkube-manager.service` and then asks
`https://127.0.0.1:8443/api/v1/system/status` whether it came back. Each run
that may install checks that first, before it downloads anything: that the
unit is installed, that its `ExecStart=` runs that binary, and that a running
service answers at that address. Where one of them is not true it refuses,
records **failed** -- the Host page's **Update check** row shows it -- and
`journalctl -u holzkube-manager-update` says which and why. Without the
check it would install a binary nobody runs and call it current, or roll
back every hour. On a machine laid out differently, two settings in
`/etc/holzkube-manager/update.conf` adjust it: `HOLZKUBE_MANAGER_SERVICE=` for
a unit with another name, and `HOLZKUBE_MANAGER_HEALTH_URL=` for a daemon that
listens only on an address of the network (`--listen 192.168.1.10:8443` gives
`HOLZKUBE_MANAGER_HEALTH_URL=https://192.168.1.10:8443/api/v1/system/status`).
A binary somewhere other than `/usr/local/bin` it does not update.

A run of the update looks for the highest release version that is a plain
`vX.Y.Z` (drafts and tags with a suffix such as `-rc.1` or `-beta.1` are
skipped) and installs it only if it is newer than what is installed; an older
release never replaces a newer installation unless you run
`holzkube-manager-update --allow-downgrade`. It downloads the release, checks
its checksum and the signature on it -- a release without `checksums.txt` or
without `checksums.txt.sig`, or whose signature `ssh-keygen` (package
`openssh-client`) does not accept, is refused. The archive has to be the one
named for that release, and the new binary's `--version`, run before the
service is touched, has to answer that version: the files of an older release,
signed as they are, are not accepted under a newer tag. Then it installs the binary
(written next to its place and moved into it, so a power cut leaves the old or
the new binary, never half of one), restarts the service and checks that it
answers on `127.0.0.1:8443`: three answers in a row, with no restart of the
service in between, within 25 tries of up to 5 seconds each and a second's
pause, so at most about two and a half minutes. If the restart fails or the
service does not stay healthy, it goes back to the previous binary and records
**rolled-back**, and it remembers that version in
`/var/lib/holzkube-manager-update/bad-version`: the hourly run does not try it
again until a newer release is published (`--force` installs it anyway).
`holzkube-manager-update --rollback` does the same by hand, takes the same lock
as the other runs and records **rolled-back**; the version it leaves is
remembered as well. Running it a second time changes nothing that is
remembered: the version already gone back to is never marked.

**What the checksum and the signature prove.** `checksums.txt` comes from the
same GitHub release as the archive. Alone it would catch a download that broke
on the way and nothing more: whoever could edit a release could publish a
matching checksum with a swapped archive. So every release also carries
`checksums.txt.sig`, a signature made with a release key whose private half is
not on GitHub; the matching public key is written into the update script
(`RELEASE_SIGNER_KEY`), and the update checks the signature before it believes
a single line of `checksums.txt`. Someone who can only write to the release
cannot produce it. What the signature does not cover is the person holding the
key: it says the release was made by whoever has it, not that its source is
sound. A release built on the maintainer's own machine carries no build
provenance (see [Checking a download](#checking-a-download)); its anchor is the
signature alone. Checking the provenance of an archive you install by hand
still tells you where a CI-built one came from.

**An update waits for a running job.** The restart an update ends with
interrupts whatever the daemon is doing, so before it downloads anything the
run asks the daemon whether a job is executing — a rolling upgrade, a removal,
a backup. If one is, the run installs nothing, records **available** and asks
again next hour; the time it first waited is kept in
`/var/lib/holzkube-manager-update/deferred-since`. After 24 hours of that it
installs anyway, because a job that hangs must not hold off the update that
repairs it, and `--force` installs at once. A parked job — one waiting for you
to decide — is not a running one and holds nothing back. A daemon that does
start again in the middle of a job continues it afterwards where the step can
be checked, and parks it where it cannot.

A rollback replaces the binary and
not the data directory: after a release that raised the directory's schema, a
rolled-back binary will not start, and [Schema 7 and going
back](#schema-7-and-going-back) says what to do then. When the update replaces its own script it first checks the
new one with `bash -n` and keeps the old one as
`/usr/local/sbin/holzkube-manager-update.previous`. What happened is recorded in
`/var/lib/holzkube-manager-update/status.json`, and the Host page's **Update
check** row shows it.

It runs 5 minutes after boot, then an hour after the last run, whoever started
it -- so pressing **Check for updates and install** on the Host page moves the
next hourly run an hour on -- each time with up to 5 minutes of random delay.

From the root of the unpacked release archive, install the script:

<!-- update-script-command:begin -->
```sh
sudo install -o root -g root -m 0755 deploy/holzkube-manager-update.sh /usr/local/sbin/holzkube-manager-update
```
<!-- update-script-command:end -->

and then the service that runs it and the timer that starts it every hour.
If units of these names are already there, written by hand, keep a copy
first and take back a hand-made service's own enablement (the shipped one
has no `[Install]` section, so an old `*.wants/` link would also run it at
every boot):

```sh
sudo install -d -o root -g root -m 0700 /root/holzkube-manager-units-before
sudo cp -a /etc/systemd/system/holzkube-manager-update.service /etc/systemd/system/holzkube-manager-update.timer /root/holzkube-manager-units-before/
sudo systemctl disable holzkube-manager-update.service 2>/dev/null || true
```

Then:

<!-- update-unit-commands:begin -->
```sh
sudo install -d -o root -g root -m 0755 /usr/local/lib/holzkube-manager
sudo install -o root -g root -m 0644 deploy/holzkube-manager-update.service deploy/holzkube-manager-update.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now holzkube-manager-update.timer
```
<!-- update-unit-commands:end -->

The service runs as root, in a sandbox that lets it write only where the
binary, the script, the previous binary and the status file live -- so
`/etc/holzkube-manager/update.conf` may not move any of those: a run that
cannot write one ends before it looks and names it in its journal. That
sandbox has not yet been seen through a real install and restart as root.
The block replaces units of the same name written by hand; to see what is
there first, run `systemctl cat holzkube-manager-update.service
holzkube-manager-update.timer`. The update script replaces the binary and
itself, never a unit, so a newer unit from a newer archive comes only by
repeating that block. While the service is not installed, the Host page keeps
**Check for updates and install** off and shows this block under its header.

To see it work, start one run by hand -- `systemctl start` waits for it --
and look at what it did:

```sh
sudo systemctl start holzkube-manager-update.service
systemctl show -p Result holzkube-manager-update.service
journalctl -u holzkube-manager-update -n 30 --no-pager
cat /var/lib/holzkube-manager-update/status.json
```

`Result=success` and an `outcome` of `current` or `updated` with a
`checked_at` of a moment ago mean it works. If a newer release is out, this
run installs it and restarts holzkube-manager. A `Result=exit-code` with
`Read-only file system` or `Permission denied` in the journal means the
sandbox stopped it; put the copied units back with
`sudo cp -a /root/holzkube-manager-units-before/. /etc/systemd/system/`,
`sudo systemctl daemon-reload` and
`sudo systemctl enable --now holzkube-manager-update.timer`.

`deploy/HOST-HELPER.md`, "The hourly update", says more, including how to
remove it.

## Configuration

Flags and `HOLZKUBE_MANAGER_*` environment variables only. There is deliberately no
configuration file: nothing to parse means nothing to migrate, and
Docker/Compose speaks environment variables natively. Precedence is
flag > environment > default.

| Flag | Environment | Default |
|---|---|---|
| `--listen` | `HOLZKUBE_MANAGER_LISTEN` | `127.0.0.1:8443` |
| `--allowed-hosts` | `HOLZKUBE_MANAGER_ALLOWED_HOSTS` | (none) |
| `--sso-only-hosts` | `HOLZKUBE_MANAGER_SSO_ONLY_HOSTS` | (none) |
| `--trusted-proxy` | `HOLZKUBE_MANAGER_TRUSTED_PROXY` | (none); see [Behind a reverse proxy](#wrong-passwords) |
| `--show-local-sign-in` | `HOLZKUBE_MANAGER_SHOW_LOCAL_SIGN_IN` | `false` |
| `--data-dir` | `HOLZKUBE_MANAGER_DATA_DIR` | `$XDG_DATA_HOME/holzkube-manager`, else `~/.local/share/holzkube-manager` |
| `--update-status-file` | `HOLZKUBE_MANAGER_UPDATE_STATUS_FILE` | `/var/lib/holzkube-manager-update/status.json` |
| `--tls-cert` | `HOLZKUBE_MANAGER_TLS_CERT` | generated on first run |
| `--tls-key` | `HOLZKUBE_MANAGER_TLS_KEY` | generated on first run |
| `--insecure-http` | `HOLZKUBE_MANAGER_INSECURE_HTTP` | `false` |
| `--dry-run` | `HOLZKUBE_MANAGER_DRY_RUN` | `false`; when on, no change reaches a node or a cluster and the service sends no alerts; see [below](#what---dry-run-refuses) |
| `--allow-prerelease` | `HOLZKUBE_MANAGER_ALLOW_PRERELEASE` | `false` |
| `--image-factory` | `HOLZKUBE_MANAGER_IMAGE_FACTORY_URL` | `https://factory.talos.dev` |
| `--sudo-window` | `HOLZKUBE_MANAGER_SUDO_WINDOW` | `5m` |
| `--session-lifetime` | `HOLZKUBE_MANAGER_SESSION_LIFETIME` | `24h` |
| `--oidc-issuer` | `HOLZKUBE_MANAGER_OIDC_ISSUER` | (none) |
| `--oidc-client-id` | `HOLZKUBE_MANAGER_OIDC_CLIENT_ID` | (none) |
| `--oidc-client-secret` | `HOLZKUBE_MANAGER_OIDC_CLIENT_SECRET` | (none) |
| `--oidc-client-secret-file` | `HOLZKUBE_MANAGER_OIDC_CLIENT_SECRET_FILE` | (none) |
| `--log-level` | `HOLZKUBE_MANAGER_LOG_LEVEL` | `info` |

#### What `--dry-run` refuses

- **Talos:** every call that changes a node, and Wake-on-LAN.
- **Kubernetes:** every request that changes a cluster, so cordon, drain,
  restarts, scale, delete, sweep, manifest apply, app power and running a
  command in a container. Reading, access reviews and requests the API server
  itself only tries (`dryRun=All`) still go through, so plans and reports are
  still shown. A power-stop, restart or remove-from-cluster job fails at its
  first step, before anything is marked or a pod is moved.
- **This machine:** reboot, power off, restarting the service and updating. The
  update check still runs.

What holzkube-manager keeps about itself, a setting or a saved address, is
stored as always.

`--version` and `--help` print and exit; the help output is generated from the
same table as the flags, so it cannot drift from them. The table above is
checked against that same option table by a test, because three options had
already been added without a row here.

`--update-status-file` is the file the update script writes as root after each
run, recording when it checked, which versions it saw and what came of it; the
daemon only reads it, for the "Update check" row on the Host page. Until the
installed update script has been replaced by a release that carries this, the
Host page says "Not recorded" there.

`--image-factory` points at a different Image Factory — a private one at an
air-gapped site, for instance. A response from it carrying a field this build
does not know is decoded past and logged as a warning naming the field, rather
than refused: the Factory adds fields without announcing them, and the
extension catalog is read on every visit to the Images screen.

Every option is logged at startup with its effective value **and where that
value came from**:

```
level=INFO msg=configuration option=listen      value=127.0.0.1:8443 origin=default
level=INFO msg=configuration option=sudo-window value=9m0s           origin=environment
```

A value that does not parse — a duration without a unit, an unknown log level —
aborts the start with a message naming the option, its origin and the offending
value. It never falls back to the default: running with a configuration the
operator believes is in force but is not is the worse failure.

The listener binds loopback by default. Exposing it on all interfaces is an
explicit decision, and it is not refused — but it is logged as a warning at
every start: a management tool reachable from every device on a flat home
network is a different security proposition entirely.

`--insecure-http` serves plain HTTP and is **refused unless the bind address is
loopback**. The session cookie grants access to cluster PKI; it does not cross a
home network in the clear.

### The Host page

**Host** in the navigation is the machine holzkube-manager itself runs on, not
the cluster: what it is (hostname, model, architecture, cores, operating system,
kernel, uptime), the service (version, how long it has run, the data directory
and its size, the last update check), and how it is doing right now (CPU usage
and load, memory and swap, the root and data-directory filesystems,
temperatures and fans, the network interfaces with their throughput). The page
asks every 3 seconds. Everything is read by the daemon from its own machine as
the request arrives -- files under `/sys`, `/etc/os-release` and `/proc`, and a
few system calls -- without root and without starting a program.

**The page keeps a day of history, as a node's page does.** The daemon's sampler
reads the machine every 15 seconds, in the same pass that reads the nodes, and
keeps the last 24 hours in the data directory. Processor, memory, network and
every sensor draw their curve over **Live**, **1 h**, **6 h** and **24 h**, the
same picker as on a node. The history survives a restart and an update: the
curves before it are still there, and the minutes the service was not running
are a gap in them. A value that could not be read at a sample is a gap too,
never a 0 -- even a single missing 15-second sample breaks the recorded curve.
(The page's own 3-second readings, drawn after the record, are joined across a
missed poll or two; they break once nothing arrived for 45 seconds.) Network is the physical interfaces only; loopback, bridges and
container links are left out, because they carry the same traffic twice.

**Under a hardened unit, CPU usage, memory and swap say "Not readable" -- by
design.** A systemd unit with `ProcSubset=pid`, as the reference installation
runs it, hides `/proc/stat` and `/proc/meminfo` from the service; the page says
why rather than drawing a 0. What cannot be read cannot be recorded either, so
the Processor and Memory charts say **"Not readable — no history"** instead of
drawing an empty axis. Network and the sensors are not hidden and draw their
curves as usual.
Load is still exact, because it comes from `sysinfo(2)` when `/proc/loadavg` is
hidden. To see the three hidden values, and to give processor and memory a
history from then on, add one line to the unit's `[Service]` section, for
instance with `systemctl edit holzkube-manager`:

```ini
[Service]
ProcSubset=all
```

then `systemctl daemon-reload` and `systemctl restart holzkube-manager`.
`ProtectProc=invisible` can stay as it is: it hides other users' processes, and
the Host page does not read those.

**The host warns when a temperature or a filesystem crosses its line.** Two
things are rated:

- **Temperatures**, each against the lines its own chip reports -- or, when the
  chip reports none, its thermal zone's trip points -- and otherwise a default
  for its kind (processor 80 / 95 °C, drive 60 / 70, board 70 / 85, graphics
  80 / 95, anything else 75 / 90). On a Raspberry Pi 5 the processor warns at
  80 °C and is critical at 110 °C, the zone's critical trip. The Pi's four fan
  stages, from 50 °C up, are when the fan speeds up and never a warning line.
- **Filesystems**, `/` and the data directory's, at 80 % of what `df` counts
  (used plus available), exactly where the meter on the page turns amber.

Processor and memory usage are not rated: nothing hangs a line on them, and
under `ProcSubset=pid` they cannot be read, so a host judged on them would never
be anything but grey. The thresholds are not configurable in this release.

**Three states, in three places.** **Healthy** (a green dot) means every
rated value was read and none crossed its line. **Warning** (an amber triangle)
means at least one did; the page lists each crossed line with its value, the
critical ones first. **Not readable** (a grey ring) means nothing crossed, but a
temperature or a filesystem could not be read, so nobody can say the host is
fine. A warning outranks "not readable", which outranks healthy. A machine with
no temperature sensor, such as a virtual machine, is judged by its filesystems
alone and says so. A sensor that is there but does not answer is not the same
thing: it is named as not readable.

The state appears in the page's header, as the mark beside **Host** in the
navigation (checked every 30 seconds while you are elsewhere), and on the wall
(see "One screen for the IT office").

**The hostname is the one the service started with.** A unit with
`ProtectHostname=yes` gives the service its own copy of the hostname at
start. A hostname changed on the machine afterwards appears on the page only
after the service has been restarted.

**"Update check" says "Not recorded" until the update script records its
runs.** The status comes from a file the update script writes as root after
each run (see `--update-status-file` above). The script installed before this
feature does not write it; it replaces itself with the recording one after the
next healthy update, and from the run after that on the page shows when it last
checked, which versions it saw and what came of it.

#### Host actions

Five buttons in the page's header act on the machine itself:

- **Check for updates** looks up the newest release through the same update
  script the timer runs (`holzkube-manager-update --check`, run by
  `holzkube-manager-update-check.service`, which the helper starts) and
  installs nothing: holzkube-manager keeps running and the page keeps its
  connection. The status box and **Update check** then name the newest release
  and the version installed here. A check that fails says so;
  `journalctl -u holzkube-manager-update-check` says why. A check that comes
  while the hourly update is running waits for it, up to a minute, and
  reports what is installed after it; if the update takes longer, the check
  fails and says another run of the update script was still going.
- **Check for updates and install** runs the same update the hourly timer runs
  (`holzkube-manager-update.service`): it looks for a newer release and, if
  there is one, installs it and restarts holzkube-manager. If there is none,
  nothing changes. To only look, use **Check for updates** -- that is why this
  button says "and install". What came of it appears in the status box and
  under **Update check**.
- **Restart service** restarts holzkube-manager. The machine and everything
  else on it keep running.
- **Restart host** restarts the whole machine, and everything running on it.
- **Shut down host** switches the whole machine off. Nothing on the page can
  switch it back on: somebody has to power it on by hand.

**Who may press them, and what they ask for.** The operator role; a reader sees
the five buttons switched off, with the reason beneath them. Each one opens its
own dialog, and every one of the five asks you to type the machine's hostname --
there is only one host, and it is the one this page runs on. That holds for the
check as well: it installs nothing, but root still acts on the machine on the
page's behalf. What you typed
places that one order, from that session, and no second. Then the password,
unless you gave it within the sudo window -- five minutes unless
`--sudo-window` says otherwise, the same as for every other destructive action;
with a provider sign-in, the provider's login instead. Each action is recorded in the audit log as `host.check-update`,
`host.reboot`, `host.poweroff`, `host.restart-service` or `host.update`, and the
typed confirmation as `action.confirm`.

**holzkube-manager does none of this itself.** The service keeps every line of
its hardening: no root, no capability, no way to reach systemd over D-Bus. A
button only leaves a one-line order in the data directory
(`/var/lib/holzkube-manager/host-order`). A small root-owned helper that you
install once -- a script and three systemd units, in `deploy/` in every release
archive -- is started by systemd when the order appears, checks that it is one
of exactly five, removes it, and runs the one fixed `systemctl` command for it.
It records what came of it in its own directory, `/var/lib/holzkube-manager-host`,
where the page reads it. **`deploy/HOST-HELPER.md` installs it**, step by step,
and says how to check it works and how to remove it again. Until it is
installed the buttons stay off, and a notice under the header names
exactly which of its files are missing and shows the four commands that install
it. The release update never installs or replaces the helper: new root code on
the machine is the operator's decision.

**A helper older than holzkube-manager.** A helper installed before **Check for
updates** existed carries out the other four orders, and their buttons work.
**Check for updates** stays off and says so, and a notice under the header names
what to reinstall -- the helper script that does not know the check, the check's
own unit, or both -- with the same install commands. Running them again from the
newer release archive adds the check; nothing else changes.

**Without the update script.** Both update buttons end in
`/usr/local/sbin/holzkube-manager-update`, the script the hourly update runs,
and the helper's install commands do not install it. Where it is missing -- or
is not owned by root, or others may change it -- **Check for updates** and
**Check for updates and install** stay off with one line saying so, the other
three buttons stay on, and a note under the header names the file and the one
command that installs it from the release archive -- the one in
[Updating itself every hour](#updating-itself-every-hour). Both come on with
the next reading of the page.

**Without the hourly update's unit.** **Check for updates and install** starts
`holzkube-manager-update.service`, the unit the hourly update timer starts too,
and neither the helper's install commands nor the update script's install it.
Where `/etc/systemd/system/holzkube-manager-update.service` is missing -- or is
masked -- **Check for updates and install** stays off with its own line saying
so, the other four buttons stay on, and a note under the header names the file
and shows the four commands that install it and its hourly timer, the block in
[Updating itself every hour](#updating-itself-every-hour). The button comes on
with the next reading of the page once the unit is installed. holzkube-manager
refuses the order the same way (`409 conflict.host-update-unit-missing`),
before it issues a confirmation or places an order, should anything ask for it
anyway.

**Without the hourly timer.** `holzkube-manager-update.timer` is what runs the
update every hour. Where the unit is installed and
`/etc/systemd/system/holzkube-manager-update.timer` is missing or masked, or is
there but was never enabled or has been disabled (no
`/etc/systemd/system/timers.target.wants/holzkube-manager-update.timer`), every
button stays on -- **Check for updates and install** starts the unit, not the
timer -- and a note under the header says that nothing runs the update every
hour, names what is missing and shows the same four commands; where only the
enablement is missing, their last line is enough. holzkube-manager reads this
from those two files, as it reads the helper's, so it does not see a timer
stopped with `systemctl stop` (it starts again at the next boot) or a timer of
another name. Without the note, the **Update check** row's age is the sign.

**Which reason comes first.** holzkube-manager asks in this order and refuses
an order for the first that applies: a container, the helper missing, the update
script, the hourly update's unit, a helper older than the check, a check already
running. On the page, a reason that holds for all five buttons -- a container,
the helper missing, a reader's role, a lost connection, an order under way, a
check running -- is said once, for the group. Otherwise each button gets its own
reason in the order above, and those share the one line beneath the buttons, in
button order: with an older helper and no hourly update unit, the line says
first why **Check for updates** is off and then why **Check for updates and
install** is; with the update script missing as well, its one sentence covers
both update buttons.

**What the page shows once you have pressed one.** A status box under the
header follows the order from start to end:

- placed, waiting for the helper to pick it up; then picked up; then started;
- for **Restart service**, **Restart host** and a **Check for updates and
  install** that finds a newer release, the page loses its connection. It keeps
  asking every 3 seconds and says **"Waiting for holzkube-manager to come
  back."** in place of the usual "not answering" notice -- also on another
  operator's page that did not place the order. When holzkube-manager answers
  again the box says it is back, with the version it runs and since when (the
  boot time for a host restart);
- **Shut down host** says the host is shut down, and that holzkube-manager
  answers again once somebody switches the machine on;
- **rejected** or **failed** means the helper did nothing, or could not do it;
  `journalctl -u holzkube-manager-host` says why -- for a failed **Check for
  updates**, `journalctl -u holzkube-manager-update-check`, since the check
  itself is what failed;
- **not picked up within 10 s, withdrawn** means nothing was watching for the
  order -- the helper's path unit is stopped or was never enabled. holzkube-manager
  takes the order back so that nobody starting the helper later carries out a
  restart that was no longer wanted; nothing was done. `systemctl status
  holzkube-manager-host.path` shows what the unit is doing. If the helper was
  busy with an update check instead, the box says so, and the order can simply
  be placed again once the check has finished;
- **no answer** means the page stopped waiting: the helper took the order but
  recorded nothing within a minute, or an action it started was not reported
  done within 15 minutes -- the host did not restart, no finished update
  appeared -- or a check within 3 minutes. The buttons come back and the box
  can be dismissed; `journalctl -u holzkube-manager-host` (for an update,
  `journalctl -u holzkube-manager-update`; for a check,
  `journalctl -u holzkube-manager-update-check`) says what happened.

One order at a time: while one waits for the helper, and while a restart or
shutdown it started is still under way, the buttons are off, and a second
order is refused. While **Check for updates** runs -- from whichever page or
client it was placed -- all five are off too: the helper waits for the check
and picks up nothing else until it records the check done or failed, so
holzkube-manager refuses every host action meanwhile. A check that never
records an end holds them for at most 3 minutes, the helper's own limit, and
not past a restart of the machine: the page then says the restart ended the
check, and offers the buttons again. An order that still waits when holzkube-manager stops is
withdrawn as it stops, and one it finds when it starts is withdrawn too. The
helper can run at boot before holzkube-manager does, though, and for an order
that was left behind all the same -- a power cut in the seconds before the
helper took it -- the net is the helper's age window: it rejects an order older
than a minute. That window is measured against the machine's clock, which a
board without a battery-backed clock restores from a saved time at boot, so it
is a net and not a guarantee.

**Not in a container.** A container has no host of its own to restart, switch
off or update, so there the five buttons stay off and say so; host actions
exist only with the systemd installation.

**A data directory other than `/var/lib/holzkube-manager`** needs one more
step: the helper's path unit watches that path, and the drop-ins in
`deploy/HOST-HELPER.md` ("A data directory other than /var/lib/holzkube-manager")
point it and the helper at yours. Without them every order is withdrawn after
10 seconds, and the service's log says so at start.

## Signing in

Two ways in, and which of them an address offers is configuration rather than a
build-time decision.

**The local account** is created by the setup wizard and authenticates with a
password. It is the break-glass credential.

**Single sign-on** is OpenID Connect against an external provider, using the
authorization code flow with PKCE. PKCE is used even though holzkube-manager is
a confidential client with a secret: the redirect carrying the code lands in a
browser on an operator's machine, and a code intercepted there is worth a
session against cluster PKI.

### Accounts and roles

The setup wizard creates one account and it is an admin, because it is the only
account and any other role would leave an instance nobody can manage. Further
accounts are created from **Settings → Accounts**, which only an admin sees.

| Role | May |
|---|---|
| `reader` | look. The fleet, the jobs, the plans, the log streams; sign out; change their own password. |
| `operator` | run the fleet: configure, upgrade, reboot, reset, remove a node; find, inspect and plan a machine to provision. |
| `admin` | everything, plus the two things whose blast radius is this instance rather than a node — managing accounts, and downloading the credentials that make this instance unnecessary. |

Only an Admin reads a configuration as it is (with Talos's own secrets
removed). For everybody below, the free-text places are hidden whole in the
config view, the plan and its diff, the drift diff and the stored patches:
`machine.files` contents, environment variables, extra arguments, inline
manifests, manifest headers, static pods, extension configuration, free-form
component settings, and any URL that carries a user or a query string. The
paths still show, so an Operator sees that something changed and where.

Admin-only reads are the ones that hand over a credential or the contents of a
cluster: the talosconfig, the kubeconfig, the etcd snapshot and its restore, the
support bundle, the audit archive, and the cluster lock — unlocking is what
makes every other destructive route reachable.

Five of those hand out something that works without this product, and they ask
for the password again like a destructive action does: the talosconfig, the
kubeconfig, a live etcd snapshot, a stored backup and the support bundle. In the
browser the click opens the password dialog (or the round trip to your identity
provider, after which you click the download again). A download does not extend
the window. A service-account token is not asked, so a script that fetches these
with a token keeps working.

**Applying a Kubernetes manifest is admin-only too**, for the reason the
kubeconfig is: a manifest can be any object, including a binding to
`cluster-admin`, so whoever may apply arbitrary manifests can make themselves
the cluster's administrator. An operator may still plan one; the form to apply
it is shown only to admins.

**Provisioning a machine is admin-only.** The run sends a machine configuration
holding the cluster's CA private keys to the address the request names, and a
machine in maintenance mode has no certificate authority that would tell it apart
from a server set up to receive them. An operator may scan, inspect and plan; the
confirmation and the button are shown only to admins.

A plan and an apply must carry the fingerprint of the machine's certificate, and
the connection that sends the configuration is refused if the machine presents
any other. The screens fill it in from the inspection; a client of the API sends
the one `POST /api/v1/provision/inspect` answered with. Compare it with the
machine's console: that comparison is what makes it mean something.

**What an operator can change on a node.** An operator may apply a change to a
node's machine configuration only if every changed path is one of these, in the
first document:

- `.machine.network`
- `.machine.time`
- `.machine.certSANs`
- `.machine.nodeLabels`, `.machine.nodeAnnotations`, `.machine.nodeTaints`
- `.machine.kubelet.nodeIP`

Anything else is refused with 403 unless an admin makes it: files, pods, images,
manifests, secrets, tokens and certificate authorities, kernel settings,
features, the cluster section. So is every change to a document beside the first
one (`KubeletConfig`, `RegistryMirrorConfig`, `TrustedRootsConfig`,
`HostnameConfig` and so on). Since Talos v1.14 that is where much of a
configuration lives, so on such a node the hostname, for example, is an admin's.
The decision is made on the unredacted comparison, so replacing one secret with
another counts as a change although the plan shows both as redacted; the refusal
names paths and never values. An operator who can change a node's network can
still redirect its traffic: give the role to people you would give the nodes to.

Every route names the least privileged role that may use it, and **a route that
names none cannot be registered**: the process refuses to start. A permission
nobody chose is not a permission anybody reviewed.

**Two changes are refused, and for different reasons.** An account cannot take
away its own admin role — another admin can, which is what stops this being one
click from nobody being able to undo it. And nothing can leave the instance with
no admin who is a person -- a service account or a break-glass token does not
count, since neither can sign in; the repair for that is a shell on the host. An account *may*
delete itself as long as it is not the last such admin: somebody leaving should not
have to ask a colleague, and a rule that made them is a rule people work around
by sharing an account.

An admin can reset another account's password without knowing the old one. Their
own change still asks for it, and that asymmetry is deliberate: the account's own
change defends against a stolen session, and a reset exists precisely because
nobody has the old password any more.

Either way, the account's other sessions end: whoever was signed in with the old
password has to sign in again, including a browser that had a request running at
the moment of the change. A reset keeps the admin's own session, and an own
change keeps the session that made it. Other accounts stay signed in. A service
account has no password to reset; it gets a new token instead.

**Upgrading from a single-account installation changes nothing.** An account
stored before roles existed has none, and that is read as admin — it was the only
account, so it could do everything, and demoting it on upgrade would be a lockout
dressed as a security improvement.

**Single sign-on links on first use only while there is exactly one account
for a person.** With two, there is no answer to "which account is this
identity", and every plausible guess is a way for a new subject at the provider
to take over somebody else's account. Only accounts for people count: a service
account never signs in through the provider, so it never makes the answer
ambiguous. (Service accounts used to count, which blocked linking on any
instance that had automation; they no longer do.)

With more than one person account, no account can be linked — or linked again
after an unlink — because there is no operation that links a chosen account.
An unlinked account stays unlinked until it is the only person account again.
The confirmation for **Unlink single sign-on** says so before the click.

### Service accounts

An identity for a machine. It has a role like any other account, it appears in
the audit log under its own name, and it signs in by putting a token on every
request:

```
curl -H "Authorization: Bearer hkm_…" https://holzkube.example/api/v1/machines
```

The token is shown **once**, when the account is created or its token is
rotated. Only a hash is stored, so a lost token is replaced rather than
recovered — and rotating is the only revocation there is: the old token stops
working the instant the new one exists.

A service account is never asked to re-authenticate for a destructive action,
and that is a decision rather than a gap. The re-authentication prompt exists
against a stolen session cookie — somebody who has the session and not the
password — and a token has no such gap: it is not something another site can
make a browser send, and there is no second secret to ask for. Requiring one
would mean giving every service account a password, which is a second and weaker
way in, or putting every destructive route out of reach of automation.

A password never signs in a service account and a token never signs in a person.
Both directions are enforced, because an identity that can be reached two ways
is an identity whose weakest way in is the one that matters.

### Why the local account stays

A cluster manager whose only route to authentication runs on the cluster it
manages locks its operator out exactly when they need it. The provider is
almost certainly a workload on that cluster; if it is down, the tool for
repairing the cluster has to still let somebody in.

Two consequences follow, and both are deliberate:

- **Discovery is lazy.** The provider's metadata is fetched on first use, not at
  start, and failing to reach it is not a startup failure. The process starts,
  the local account works, and the sign-in page says single sign-on is
  unavailable.
- **The password is never removed**, only restricted by address.

### Restricting the password by address

`--sso-only-hosts` names the hosts on which the local password is refused --
to sign in, to open the sudo window, and to run setup. Everything else about
those hosts is unchanged.

On such a name the sign-in page can also say where the local account still
works (the address of a host you did not mark SSO-only). That address is shown
before anyone has signed in, and it is usually a LAN one, so it is **off**:
turn it on with `--show-local-sign-in` only when the SSO-only name is not
published to the internet.

```sh
holzkube-managerd \
  --listen 0.0.0.0:8443 \
  --allowed-hosts manager.example.com \
  --sso-only-hosts manager.example.com \
  --oidc-issuer https://idp.example.com/application/o/holzkube-manager/ \
  --oidc-client-id holzkube-manager \
  --oidc-client-secret-file /run/credentials/oidc-client-secret
```

That instance answers on its LAN address with both ways in, and on
`manager.example.com` -- the name a reverse proxy publishes -- with single
sign-on only.

**What this rests on.** The policy keys on the `Host` header, so it is exactly
as trustworthy as the network path that decides which Host can reach the
process. It holds when the public name arrives only through a proxy that
publishes that one name, and the port this server binds is not itself forwarded.
It does not hold if the bind port is reachable from the internet directly: a
caller who can open a socket to it chooses its own `Host`. The Host allowlist is
what makes the header meaningful at all -- an unlisted name is refused before
any of this is consulted.

`--sso-only-hosts` without a configured provider is refused at start: that host
would decline the password and have nothing to offer instead.

On the public address a single sign-on always goes to the provider first, and
the answer comes back from there: an identity that is not linked to an account
is told so (`bind-host`), whatever the instance holds. The address does not tell
anybody, before they have signed in at the provider, whether anything here is
linked.

On the local network address, the answers before anything is linked are:
`setup-required` when there is no account at all (setup creates the first), and
`no-person` when only service accounts are left — setup refuses then, because
accounts exist, so an admin creates an account for a person under Settings →
Accounts, or with an admin service account's token through
`POST /api/v1/users` when no person is left.

### Linking the account to a provider identity

The first sign-in through the provider binds the identity -- issuer and `sub` --
to the one account for a person. `sub` is the join key rather than the username,
because a username can be reassigned to a different person at the provider while
`sub` is defined to be stable.

Binding is refused on an SSO-only host. Binding on first sign-in is trust on
first use, and requiring it to happen off the public address puts that trust
behind the same boundary the break-glass account already sits behind, instead of
offering it to whoever reaches the public name first. In practice: sign in
through the provider once from the local network, and the public address works
from then on.

**Who can link, and when.** While the one person account is not linked — on a
fresh install, after an unlink, or once the instance is down to one person — the
first single sign-on that completes from an address that accepts the password
links that account, whoever completes it. Nothing ties the provider's account to
yours beyond that: it is trust on first use. The window is open from the unlink
(or from setup) until the next such sign-in, and it is as small as you make it:
link right after unlinking, then check Settings → Accounts — your account should
say `single sign-on via` the provider you expect. Every link is in the audit log
as `user.identity-link`, with the account, the provider's host and the address
it came from (never the `sub`), and a link that was refused is there too, with
the reason. Every later sign-in through the provider is there as
`auth.oidc.login`, and every re-authentication as `auth.oidc.sudo`, refused ones
included.

**With a provider that has more users than you, that window is theirs too.**
"Whoever completes it" means anybody your provider lets sign in to this
application: a colleague, a family member, a guest account. While the account
is unlinked, the first of them to complete a single sign-on from the local
network becomes that account -- with its role, admin included -- and you find
out when your own sign-in is refused. holzkube-manager cannot tell your identity
from theirs before the link exists; that is what trust on first use means. So
restrict the application at the provider to the people who may administer this
installation (a group or a policy binding in the provider), and keep the window
short: link straight after setup or an unlink, and check the account's Sign-in
column afterwards.

**Unlinking.** Settings → Accounts → **Unlink single sign-on** removes an
account's link, issuer and `sub` both, so that the next first sign-in can link a
different identity. The Sign-in column shows which provider an account is linked
to by its host only (`idp.example.com`), never the `sub`. Only an admin can
unlink, it asks for re-authentication like every other account change, and it
is recorded in the audit log as `user.identity-unlink`, naming the account
whose link it removed and never the issuer or the `sub`. It is refused for an account that is not linked.

A service account never signs in through the provider, whatever is stored: a
binding on one is ignored at sign-in. An earlier release could still make one —
first-use linking used to count every account, so an instance whose only
account was a service account linked the provider to it. The Sign-in column
shows such a leftover link, and **Unlink single sign-on** removes it.

An admin may unlink their own account; the account keeps its password and its
role. But on an address that only accepts single sign-on the password is
refused, and linking is refused there too — so the link is made again from the
local network address.

**Unlinking ends the sessions that came in through the link.** A session that
signed in through the provider lives only as long as the identity it came in
through is linked to its account: after an unlink it is signed out at its next
request, wherever it is open. Sessions opened with the password go on. That
makes the unlink the way to throw somebody out who should not have been linked
— removing the account would do it too, but the only admin cannot be removed.

When you unlink your own account from a session that came in through single sign-on,
that session is the one that ends: the page goes to the sign-in page. Sign in
with the password on the local network. Signing in through single sign-on there
links whichever provider is configured at that moment — the old one, if you
have not switched yet.

### Switching providers

Moving to a different identity provider changes the issuer, and an account
linked to the old one refuses the new one: a link is never moved by a sign-in.
The order, using `192.168.1.10` as the local network address and
`auth.example.com` as the new provider:

1. Point `--oidc-issuer`, `--oidc-client-id` and the client-secret file at the
   new provider (`https://auth.example.com/…`) and restart the service. Until
   the next step, a single sign-on on `192.168.1.10` says the instance is linked
   to a different account.
2. On `https://192.168.1.10:8443`, sign in with the password.
3. Settings → Accounts → **Unlink single sign-on** on your account, confirm, and
   re-authenticate with the password.
4. Sign out, then sign in through single sign-on on `192.168.1.10` — right
   away: until this sign-in, whoever completes a single sign-on at the new
   provider from the local network links your account. That first sign-in links
   the new provider's identity.
5. Settings → Accounts should say `single sign-on via auth.example.com` on your
   account. The public address (`manager.example.com`) works again.

If you did step 3 from a session that came in through single sign-on, that
session ended with the link and you are on the sign-in page: sign in with the
password (step 2), not through single sign-on, if the issuer still points at the
old provider.

Why this order: unlinking while the old provider is still configured lets one
click re-link the identity you just removed, because the old provider usually
still has you signed in. Switching the issuer first means the only identity that
can arrive is the new one.

Step 4 is refused while there is more than one account for a person (service
accounts do not count); the unlink confirmation in step 3 says so before you
click.

### The client secret

Prefer `--oidc-client-secret-file`. A systemd unit file is world-readable, so an
`Environment=` line in one puts the secret in front of every account on the
host; systemd `LoadCredential=` and Docker secrets both present a file instead.
Giving both forms is refused rather than resolved by precedence.

### Re-authentication and signing out

A destructive action needs an open sudo window. For a provider session
that is a round trip with `prompt=login` and `max_age=0`, and the returning
`auth_time` claim is checked: a provider that answered from an existing session
has not re-authenticated anybody, and accepting it would make the sudo gate a
redirect with no proof behind it. A provider that sends no `auth_time` at all
cannot demonstrate freshness and is refused.

Nothing runs while you are at the provider. When you come back, a deletion can be
run with one press from the window that names it; every other action, rotating a
service account's token among them, has to be run again on its own screen, where
its answer is shown. A rotation replayed out of sight would stop the old token
and throw the new one away.

Signing out of a provider session goes through the provider's RP-initiated
logout. Ending only the local session leaves the provider signed in, so the next
sign-in returns immediately -- indistinguishable, to the operator, from the
sign-out having been ignored. The sign-out is a request the page sends, not a
link: as a link, any other web page could have signed you out by pointing at it.

### Wrong passwords

A wrong password makes the next attempt from the same address wait: a quarter of
a second after the first, doubling, never more than thirty seconds. A wait over
half a second is answered `429` with `Retry-After` instead of being held open.
Nothing is ever locked: once the wait has passed the right password works, and
it clears the count.

The sign-in and the re-authentication for a destructive action share that count,
so switching between them earns no fresh start. An attempt is counted **before**
the password is checked and taken back only when it turns out right, so a burst
of attempts sent at once does not all get checked: one goes through, the rest
wait or are told to come back.

The re-authentication counts per account as well as per address, and it has the
same per-address request limit in front of it as the sign-in. **Ten wrong
re-authentication passwords in a row for one account end the session that sent
the tenth**: whoever holds a session cookie but not the password stops being
able to guess with it. The operator who mistyped ten times signs in again, and
signing in clears the account's count.

**Behind a reverse proxy, everybody is one address** unless the proxy is named.
Every limit here counts by the address of the connection that reached the
daemon, and behind a proxy that is the proxy's: all clients coming through it
share one count and one request bucket, so a stranger guessing passwords on the
public name slows the sign-in for everyone else. `--trusted-proxy` takes the
proxy's address or range, for example `127.0.0.1` or `10.0.0.0/24`. A connection
from there is counted and logged under the client the proxy appended to
`X-Forwarded-For`, read from the right past any other named proxy; what a caller
wrote further left is never reached. It is off by default, because without a
proxy in front the header is whatever the caller chose. Name only machines that
run your proxy: whoever connects from such an address decides which address is
written down.

## Data directory

Everything lives in one directory, `0700`, with `0600` contents:

```
cert.pem  key.pem      TLS material
settings.json          instance settings: wall links, and the webhook address of the alerts
VERSION                the schema version, for forward-only migrations
users/                 operator accounts
sessions/              server-side sessions
audit/                 append-only JSONL, one file per day
alerting/              what was announced, the last events and delivery; no address
clusters/              the clusters this instance manages
cluster-secrets/       each cluster's PKI, separate from the cluster record
machines/              the node inventory, flat and keyed by UUID
jobs/                  long-running operations, so a restart resumes them
patches/               reusable configuration patches, versioned
config-baselines/      per node, the last configuration seen, redacted (drift detection)
bootstrap/             the etcd bootstrap lease and its intent records
backups/               tarballs, from a migration or from `backup`
upgrade-snapshots/     the etcd snapshots: before an upgrade, before a restore and scheduled (not in backups)
```

It is plain files on purpose: readable, and backed up with `cp` — or with the
subcommand below, which excludes the things that should not be in a backup.

The directory is created with `0700` if it does not exist. An existing directory
is left exactly as it is — the store refuses to start on a data directory that is
group- or world-accessible, and quietly fixing it would hide the mistake instead
of reporting it.

### Backups

```sh
holzkube-managerd backup            # writes a tarball into the data directory
holzkube-managerd backups           # lists what is there, newest first
holzkube-managerd restore FILE      # backs up what is there, then replaces it
holzkube-managerd verify-audit      # checks the audit hash chain
holzkube-managerd break-glass       # a short-lived admin token, on this machine
```

`break-glass` prints an admin token without a sign-in, for the case where the
only way in is the machine itself. It grants nothing new -- whoever can open the
data directory already holds everything in it -- so what it adds is a supported
and audited way to use that, instead of hand-editing the store. It expires in
fifteen minutes by default, it is always the one account named `break-glass`,
and the act is written to the audit archive with the local user's name. No HTTP
route carries it, and a test keeps one from appearing.

They are subcommands of the same binary because the backup format, the
permission rules and the chain's hashing all live in this build. A backup
written by one version and refused by another is not a backup.

**A backup is safe to take while holzkube-manager is running.** Every record is
written atomically — temporary file, fsync, rename — so a tarball taken
mid-write captures either the old record or the new one and never half of one.

**A restore is not.** It refuses while another instance holds the data
directory, and it backs up what is there before it starts: a restore that went
wrong without one would have replaced a working installation with a broken one
and left nothing to go back to. Every entry in the archive is checked against
the destination before a byte is written, because `../../../etc/shadow` is a
valid tar entry.

The archive is unpacked in full into a staging directory inside the data
directory, and read to its end, gzip checksum included, before anything that is
there is touched. A truncated or damaged archive is refused with the data
directory exactly as it was. Only then are the current contents swapped out for
the staged ones, so **the restored directory is the backup and nothing else**:
a record written after the backup was taken is gone afterwards (it is in the
pre-restore backup). What a backup never contains stays where it is: `backups/`,
`upgrade-snapshots/`, `etcd-restore/` (a snapshot uploaded for an automated
restore, and what that restore has sent) and the lock file.

A backup contains every secret in the data directory verbatim. It is `0600`
inside the `0700` directory; copying it somewhere else copies those secrets.

### Schema 7 and going back

The version that brings drift detection raises the schema of the data directory
from 6 to 7 and creates `config-baselines/`: one file per node, the last
configuration the daemon read from it, redacted the way the Config view is. The
migration runs on the first start of that version. Before it changes anything
it takes a backup, `backups/pre-migration-6-to-7-<time>.tar.gz`, and it puts
nothing into the new directory: a baseline exists only because a node was read.

A binary from before that version refuses the directory afterwards and does not
start (`migrate: data directory is newer than this binary`), because an older
binary that carried on would rewrite records whose shape it does not know. That
matters for the hourly update, which -- as described under
[Updating itself every hour](#updating-itself-every-hour) -- goes back to the
previous *binary* when the service does not come back healthy, and not to a
previous directory. A rollback after the new version has started once therefore
leaves a service that does not start, because the old binary meets a version 7
directory. There are two ways out:

- install the new binary again, which is the way forward; or
- go back to the old one for real: with the old binary, run
  `holzkube-managerd restore <data-dir>/backups/pre-migration-6-to-7-<time>.tar.gz`.
  That puts the directory back to the version 6 state of the moment before the
  migration, so whatever was changed since is gone, and it takes a backup of what
  is there first, as every restore does. The `config-baselines/` directory goes
  with it, because a version 6 backup does not contain it; the newer version
  creates it again on its next start and fills it as nodes are read.

What is in `config-baselines/` and what is not (secret values are replaced, a
few kinds of field are stored as the Config view shows them) is described under
[Configuration drift](#configuration-drift).

### In a container

`compose.yaml` in this repository is the whole setup. The image runs as uid
65532 from `scratch`, the data directory is a declared volume, and the published
port is bound to loopback by default — the dashboard shows every node's state
and the API can wipe a machine, so putting it on a LAN address is a deliberate
act.

```sh
docker compose up -d --build
```

Scratch rather than alpine or distroless: the binary is static and embeds its
own web assets, so it needs neither a shell nor a package manager, and both
would be a way in that this has no use for. It does carry the public CA bundle
— the Image Factory is a public HTTPS service, and without it every schematic
and version route answers `502` while the container looks perfectly healthy.

The image is built and run: `docker compose up -d` reaches `Up (healthy)`,
survives a restart with its state, and the data directory inside the volume is
`0700` owned by uid 65532. What has *not* been exercised is provisioning a real
machine from it; treat that path as untested until somebody has done it.

### Blast radius — stated plainly

This directory holds cluster CA **private keys**. Anyone who can
read it can mint an admin `talosconfig` and an admin `kubeconfig`, and can
therefore wipe every machine in the cluster. **The holzkube-manager data directory is
equivalent to root on every managed node.**

Two consequences, neither of which code can fix:

1. The host running holzkube-manager is inside the cluster's trust boundary. It deserves
   control-plane-grade treatment, not "that Raspberry Pi in the corner".
2. Compromise of the host is compromise of the cluster. There is no partial
   credential design that avoids this — generating machine configuration
   genuinely requires the CA key.

There is no encryption at rest in this version. The honest mitigation is
full-disk encryption (FileVault, LUKS) plus host hygiene, and saying so is
better than implying a defence in depth that does not exist.

## Audit log

Every mutating request writes two records — the intent before the action, the
outcome after — chained by `hash_n = sha256(hash_{n-1} || canonical_json(record_n
without its hash field))`. The chain is verified at startup, not behind a
button, and a break is reported through `GET /api/v1/system/status` and shown
as a banner in the UI.

The chain is tamper-**evidence**, not tamper-proofing: anyone who can write to
the data directory can rewrite the whole chain. The hashes use no key, so a
rewritten archive whose hashes were recomputed verifies as intact; what the
chain catches is an edit, a deletion or a truncation by somebody who did not
recompute every hash after it. Shipping records off-box is the only real answer
and is not in this version.

A power loss or a full disk can leave the last line half written. The server
then starts all the same: it moves that line into `audit-<day>.jsonl.torn-<line>`
beside the file, and the chain check reports the file and line for as long as it
looks at that day.

`holzkube-managerd verify-audit` runs the same check on demand and exits
non-zero on a break, so a cron entry or a monitoring check can use it without
parsing output.

Input parameters are redacted through an **allowlist**: a field not explicitly
listed is written as `<redacted>`, and so is a listed field whose value is not
of the type it holds (text sent where a switch belongs). The direction is the
point — a denylist forgets the next secret, and this log is kept forever with no
deletion path. A secret typed into a listed text field is still written.
`cmd/holzkube-managerd/allowlist_test.go` asserts that every audited route has an
entry, in both directions.

### Supported Talos versions

v1.12 to v1.15. A node outside that range is marked in the node list and every
version-dependent action against it is refused — the client library would
happily talk to it, which is the problem: an untested API surface that answers
is worse than one that refuses, because the divergence surfaces later, on a
cluster.

Pre-releases are inside the range and are refused anyway unless the instance was
started with `--allow-prerelease`. Everything this product guarantees about a
node is a claim about released Talos.

## Support bundle

When something is broken, one archive with what somebody debugging this cluster
would otherwise collect by hand: per node the facts, the service list, the Talos
and Kubernetes versions, disks, links, extensions, etcd status, recent logs and
`dmesg`, plus the machine configuration **with every secret removed** — and the
audit tail and this instance's own metadata.

Two ways in, because they are reached from different places:

```sh
holzkube-managerd support                      # on the host, when the interface is part of what is broken
holzkube-managerd support --cluster=ID --out=FILE
```

An installation with one cluster is not asked which; one with several is told
its names rather than made to guess. The subcommand opens the store directly,
so it cannot run while holzkube-manager is running — and it says so, naming the
route to use instead.

The other way in is a link on the cluster card, because during an incident an
operator is usually in a browser, and telling them to find an SSH session first
is telling them to do the collection by hand after all.

**A node that does not answer is the point, not an error.** It contributes its
stored record plus a file saying which node and why; the run continues, and the
manifest lists every gap. A collection that stopped at the first dead node would
produce nothing exactly when it matters.

The subcommand says in its own manifest that it reached no node: it takes the
store's lock, so holzkube-manager is not running, so the bundle is the stored
half. Claiming otherwise would be a bundle whose gaps are invisible.

Configurations go through the same two redaction passes the config screen uses,
and a file that still contains a PEM private key afterwards is **left out** with
the gap recorded — a bundle that leaks a certificate authority is worse than one
missing a configuration. The acceptance test walks entropy over every file in
the archive, looking for the simulated cluster's real CA key and for its base64
body without the PEM armour.

The bundle is stricter than an Admin's config view, because it is meant to be
handed to somebody else: everything in the free-text places is hidden whole --
`machine.files` contents, environment variables, extra arguments, inline
manifests, manifest headers, static pods, extension configuration, free-form
component settings -- and so is any URL that carries a user or a query string.
The same masking applies to what accounts below Admin see (see "Accounts and
roles"). The logs in the bundle are not masked.

Logs are capped per stream. The **newest** bytes are kept, cut on a line
boundary, with a first line saying how much was dropped.

## Labels and machine classes

Labels are your words about a machine — `rack=b3`, `storage=nvme`, `owner=ops` —
set on the node's page. Nothing the node reports ever changes them, and that is
the whole point: a set of machines chosen by label stays the same set across a
reboot, and one chosen by observed facts does not.

A **machine class** is a named set, chosen by those labels, listed under the
nodes table. It is a question rather than a group: a machine joins by being
labelled and leaves by being unlabelled, and the membership is worked out
whenever the class is read. There is one place to look when it is not what you
expected.

Every condition has to hold. A class with no conditions is refused rather than
stored — it would match nothing, and the reading that makes it match everything
is the one that costs a cluster.

### Encrypting a node's disks

A machine being provisioned can have its system volumes encrypted with LUKS2 —
**STATE**, which holds the node's own secrets and certificates, and
**EPHEMERAL**, which holds whatever the workloads write.

**It is decided at install or not at all.** Talos encrypts a system volume while
the volume is empty; handing the same configuration to a node that is already
installed does not encrypt what is on it, does not fail, and does not warn. So
this is a checkbox on the provisioning screen and there is deliberately no way
to turn it on later — a switch that reported success and changed nothing would
be worse than no switch.

Two key kinds are offered:

- **derived from the machine (`nodeID`)** — protects a drive that leaves the
  machine: a disposal, a warranty return, a stolen disk. It does not protect
  against anyone who has the machine, and the screen says so next to the choice.
- **sealed by the TPM** — strong, and only with SecureBoot. The seal is a
  statement about which kernel booted, and without SecureBoot that measurement
  can be produced by a kernel somebody else chose. holzkube-manager knows which
  image the node is about to boot, so it refuses the combination rather than
  installing the weaker thing quietly.

Two are refused, with the reason rather than a validation error:

- **a passphrase in the configuration** — Talos stores the STATE volume's
  encryption config in META in cleartext, so the passphrase protecting the disk
  ends up on the disk. It would also be in this installation's store and in
  every backup of it.
- **a network key server (KMS)** — the strongest of the four, and taking it
  would mean this product runs that server. A node whose key server is down does
  not boot. holzkube-manager runs outside the cluster so that it is there in the
  failure where the cluster is not; a fleet that cannot boot without it would be
  the opposite arrangement.

### Which installer a machine gets

The provisioning screen asks whether the machine booted the **SecureBoot** image.
It has to ask: a schematic id builds both variants, and which one was written to
the USB stick is not recoverable from the id. The answer picks the installer.

Up to Talos v1.13 that choice matters: the ordinary installer is a different
image and does not produce a SecureBoot node. From v1.14 the public Image Factory
serves one signed installer under both names, so a SecureBoot machine stays
SecureBoot with either. The request still names the SecureBoot repository,
because a self-hosted Factory may behave differently.

The installer reference is then **resolved against the Image Factory** rather
than assembled, so it names the repository that actually answers, carries
SecureBoot, and points at the Factory this installation was configured with. If
it cannot be resolved the plan is refused rather than falling back: up to Talos
v1.13 (or with a self-hosted Factory that differs) the ordinary installer gives
you a node that installs, joins, and is not SecureBoot, and nothing afterwards
says so.

### Upgrades and SecureBoot

An upgrade plan reads how each node actually booted and resolves that node's
installer accordingly. Up to Talos v1.13 it has to: upgrading a SecureBoot node
with the ordinary installer takes SecureBoot away from it — and the upgrade
succeeds, the node rejoins, and nothing says so. From v1.14 the two names carry
the same signed image on the public Factory (see *Which installer a machine
gets*), and the plan still asks for the matching one.

The fact is read from the node rather than remembered from when this
installation provisioned it, because it may not have been the one that did. A
node that will not answer is blocked rather than upgraded on a guess: either
guess is wrong for half a mixed fleet.

### Updating Talos

The **Upgrades** screen starts with a button, *Check for a Talos update*. It
compares what each node last reported with the newest stable Talos this
installation can install and read, and it says what it found: up to date, or
*Talos v1.14.2 is available*, with the release notes of the version the next run
installs. The dashboard shows the same finding as a small badge on the cluster.
Asking reads no node and starts nothing. A release newer than the range this
build supports is not offered, however stable: the product could not read that
cluster's configuration (the weekly upstream check is what raises those).

A cluster more than one minor behind is several runs, because Talos upgrades one
minor at a time. The banner names the first run, and each hop is planned,
snapshotted and confirmed on its own, with the health gate looking again in
between. There is no "update to latest" button, on purpose.

*Plan the update to vX* fills in the form and shows the plan: every node, in the
order it will be walked (control plane first), with the installer it will get
(SecureBoot read from the node, never assumed), the schematic, and the health
gate's numbers. Then two things stand between the plan and the start:

1. **A fresh etcd snapshot, taken here.** Talos asks for a snapshot before an
   upgrade because a cluster that loses its quorum comes back from one or not at
   all, and a rolling upgrade is the operation that can cost a quorum. *Take the
   snapshot now* streams it from a control-plane node into `upgrade-snapshots/`
   in the data directory (`0600`, the newest two per cluster, not in backups). It
   counts for **60 minutes** -- and so does a scheduled one (see *Scheduled etcd
   backups* below), whichever is newer. The server refuses to confirm or start a Talos
   upgrade without one -- an API client gets `409 conflict.snapshot-required` --
   and an instance that cannot keep snapshots refuses too. A failed or empty
   stream leaves nothing that counts as a snapshot.
2. **The cluster's name, typed.**

The job then upgrades one node at a time, with the health gate evaluated before
each, and verifies every node afterwards (version, schematic, services). The gate
asks every control-plane node in the inventory, and it refuses when etcd lists a
voting member that none of them answered as -- a member added by hand, or one a
removal left behind -- because a voter it cannot ask is not one it can count on. It does
not undo an upgrade; see *It verifies upgrades and does not undo them* below for
what a rollback is and is not. The snapshot is the way back from the one failure
a rollback cannot help with.

**Workers have a gate of their own.** Before anything is installed on a worker,
a step of its own (*check Kubernetes can spare ...*, one before every node's
upgrade) checks that every other node is Ready (a node you switched off on
purpose, *Disabled* here, does not count and is named) and asks the cluster, in
a dry-run eviction, whether each pod a drain would move may go. It never changes
a workload. If the gate is closed it asks again every ten seconds for up to five
minutes, because the second worker of a rolling upgrade meets it while the first
one's pods are still coming back; then the step ends with a sentence, and nothing
was pulled or started on the node. A budget that allows no disruption at all (a
single replica with `minAvailable: 1`) stops it **with no way past it**: raise
the replica count, loosen the budget or move the load, then start the upgrade
again. On a node the job is going to drain (Talos 1.13 and later), a pod that no
controller owns stops it too: the drain does not move such a pod, because
nothing would recreate it. On a Talos 1.12 node it is only named.

**Installing and restarting are two steps.** From Talos 1.13 the upgrade call
only writes the new system to disk, so the job then restarts the node, asking the
gate again first. Talos 1.12 drains and restarts by itself, and the job leaves
that to it.

**The node is drained before its restart, and uncordoned after it.** Every node
upgraded this way, control plane and worker, a cluster of one included, is
cordoned and drained with the same drain a removal uses: pods are evicted, never
deleted, every PodDisruptionBudget is honoured and asked again for up to ten
minutes, and pods with an `emptyDir` move and lose its contents. Once the node
runs the new version, the job waits for Kubernetes to report it Ready (a node
that was not Ready before is not waited for) and uncordons it.

- A node that was cordoned before the run stays cordoned.
- A drain that does not finish stops the run **without restarting the node**, and
  names the pod and the budget. The new system is installed, so the node's next
  boot runs it. The job takes back the cordon it made, or says that it could not.
  The same holds when the gate refuses just before the restart. Pods already
  evicted stay evicted.
- A node that does not come back, or not Ready, stays cordoned, and the job says
  so: `kubectl uncordon <name>` once it is well. A run you cancel also leaves its
  cordon in place.
- A daemon that restarts during a run carries on, and still knows which cordon
  was its own.
- A cluster this product has no Kubernetes access to is restarted without a
  drain, and the steps say so. A Kubernetes that does not answer stops the run
  before the restart -- also on a cluster of one.
- With `--dry-run` nothing is cordoned or evicted.

What the gate does not do: it is a snapshot (the gate evicts nothing, and the
cluster can change before the drain); it asks one pod at a time (two pods of a
budget that allows one disruption both pass, and the budget that is dangerous is
the one that allows none, which it finds); and the preview in the plan does not
show it, because it runs only in the job. Control-plane nodes keep their etcd
gate and get no check here, a locked node is skipped, and the Kubernetes upgrade
has no such gate because it does not reboot a node. A cluster this product has
no Kubernetes access to gets a step that says the gate did not run; a Kubernetes
that does not answer refuses.

### Scheduled etcd backups

*Upgrades -> Backups* (under the etcd panel) keeps etcd snapshots on a schedule.
It is **off until you turn it on**. Pick *every 6 hours*, *daily* or *weekly*, say
how many to keep (7 unless you say otherwise, at most 60), and save -- an
administrator's setting, behind the password prompt like the others. *Run now*
takes one immediately, as a job, whatever the schedule says.

What it does and does not do:

- **It is the same snapshot the upgrade takes**, in the same place
  (`upgrade-snapshots/` in the data directory, one folder per cluster, `0600`),
  taken from the first healthy control-plane node that answers. A scheduled one is
  labelled *scheduled* and a pre-upgrade one *before an upgrade*; each kind is
  pruned by its own count (the schedule's *keep*, and the newest two for the
  upgrade), so neither can push the other out. A recent scheduled snapshot also
  satisfies the "fresh within 60 minutes" rule of a Talos upgrade, so a daily
  schedule does not mean a second snapshot right before an upgrade you start soon
  after it.
- **It runs as a job.** It takes the cluster's one lease, so it never overlaps an
  upgrade or a reboot: when another job holds the cluster, or the cluster cannot
  be reached, or it is switched off, the run is *skipped* and the panel shows the
  reason. It then tries again within an hour instead of waiting a whole interval.
  The time of the last attempt is on disk, so a restart does not run it twice,
  and the start is jittered by a few minutes.
- **It will not fill the disk.** A run needs **twice** the snapshot's size free
  where the data directory is; below that it is skipped with the numbers, and
  nothing is written. The panel shows the free space.
- **It tells you when it has stopped.** A schedule whose last snapshot is older
  than **twice its interval** is *backup overdue*: a badge on the panel, a line on
  the cluster's card on the Clusters screen, and `holzkube_etcd_snapshot_overdue`
  (with `holzkube_etcd_snapshot_age_seconds`) on `/metrics` for your Prometheus.
- **The list shows time, kind, size and SHA-256**, and each row downloads. The
  checksum is also a `<name>.sha256` file beside the snapshot, in the form
  `sha256sum -c` reads, so you can check a copy you moved. A download needs an
  administrator and is recorded in the audit log although it is only a read:
  **a snapshot holds every Kubernetes secret of the cluster.**
  A download takes as long as the link needs. One that breaks off on the way --
  the live snapshot and the support bundle too -- is reported by the browser or
  client as failed; what it saved is not a usable file.

**The honest limit: the backups stay on the same device as the manager.** On a
Raspberry Pi that is its SD card or disk. They protect against a bad upgrade, a
lost etcd or a mistake in the cluster; they do **not** protect against losing the
device, and they are deliberately not part of the data-directory backup. There is
no remote export. If the cluster matters, download the snapshots that matter from
time to time and keep the copies somewhere else -- and check the SHA-256 of the
copy.

Restoring takes any snapshot file, including one downloaded from here: see
*Restoring etcd* below.

### Upgrading Kubernetes

A Kubernetes upgrade runs in the order `talosctl upgrade-k8s` uses:

1. **Pull** every image the run will install onto every node first. A registry
   that cannot be reached or a version that does not exist fails here, before
   anything has been restarted.
2. **The control plane, one component at a time**: the API server on every
   control-plane node, then the controller manager, then the scheduler — the
   server before its clients. Each node waits until it reports the pod back,
   ready, on the new image, and the etcd health gate runs before each node.
3. **kube-proxy**: its image in the control-plane configuration and in the
   DaemonSet, and the step waits for the rollout. A cluster whose CNI replaces
   kube-proxy has none, and the step says so.
4. **The kubelets**, node by node, control plane first.

Every change is written the way a configuration apply writes one: the node's
current configuration is read, the image is merged into it, and the whole
configuration is applied without a reboot. A Talos v1.14 configuration keeps
each component in a document of its own (`KubeAPIServerConfig`, `KubeletConfig`,
…), an older one in the v1alpha1 fields, and the change goes where the node
keeps it.

A target more than one minor away is a chain. Kubernetes does not let the API
server skip a minor on the way up, so the plan names every minor in between and,
as its last step, the version you chose. Each step on the way is the **newest
stable patch** of its minor, never `.0`: the first release of a minor is its
oldest and least fixed one. The patch comes from
`https://dl.k8s.io/release/stable-1.N.txt`, one small request for each minor in
between, all of them at the same time under one short shared deadline. A target
in the running minor or the next one needs no request at all.

If that source cannot be reached, or answers anything but a stable version of
the minor that was asked for, the plan is blocked with a sentence saying so, and
so are confirming and starting it. Nothing is filled in with `.0` instead, and a
target in the next minor can still be planned. The source has no setting: unlike
`--image-factory`, there is no option, variable or field to point it somewhere
else, so a site that cannot reach dl.k8s.io plans single steps only.

The chain is a hint and not a lock. The run installs the version you typed, in
one run; to follow the chain, type its first step as the target and plan the next
one afterwards.

This has run against the simulator and a fake Kubernetes API, not yet against a
real cluster.

### Certificates

holzkube-manager reaches a cluster with an admin certificate it minted for
itself at adoption, from that cluster's own Talos certificate authority. It is
good for a year, and when it expires **every node in that cluster becomes
unreachable at once** — the cluster is fine, and this can no longer get into it.

So the cluster card counts down, and escalates: a badge at 90 days, a banner on
every page at 30, red at 7. Each card carries the button that answers it:
**Renew this cluster's certificate**.

Renewing touches no node and restarts nothing. A node trusts the *authority*,
not any particular certificate issued from it, so a fresh one is accepted the
moment it is presented.

The new certificate is proven before it is kept. Minting one is trivial; the way
this goes wrong is replacing a working credential with one that is not, and
finding out at the moment the old one expires — precisely when nobody can get in
to fix it. So a connection is opened with the new certificate and a node has to
answer through it before anything is written, and every machine in the cluster
is tried, because "this certificate does not work" and "the node I picked is
switched off" are different findings. If none answers, **the old certificate is
kept and nothing changes**; the message says so rather than reporting a broken
cluster.

Two refusals worth knowing:

- **the stored bundle has no authority key.** The cluster was adopted from a
  talosconfig carrying an admin certificate and nothing to issue from. Import it
  again with a talosconfig that carries the authority, or take a fresh one from
  a control-plane node with `talosctl config new`.
- **no node accepted it.** Either the cluster is unreachable, or its authority
  was rotated outside this tool — see *What this product does not do*.

`holzkubectl renew-certificate <cluster>` does the same thing, which is what
makes this a cron entry rather than a banner somebody has to be logged in to
see. A failed run leaves the old certificate in place, which is what makes that
defensible.

### Certificates inside the cluster

The admin certificate above is the one holzkube-manager holds. The certificates
*inside* the cluster are Talos's: the Talos API server certificate and its
authority on every node, and on a control plane the etcd server and peer
certificates and authority and the Kubernetes API server certificate and
authority. The cluster card lists them under **Cluster certificates**, soonest
first, read from every control-plane node a minute after start and then every six
hours. Until the first read it says *not read yet*, never *fine*.

Two kinds, because they fail differently:

- **An authority** is never renewed by Talos. Its date is one to plan a CA
  rotation for, and it climbs the same ladder as the admin certificate: a badge at
  90 days, a banner on every page at 30, red at 7.
- **An issued certificate** is renewed by Talos long before it runs out, so being
  close at all is the fault: a banner at 14 days and red at 3 mean a rotation is
  stuck on that node.

A control plane that does not answer keeps its last reading on the card (a node
that is down for a reboot would otherwise take its certificates off the screen
when you are looking at it) and the card says how many answered. The wall shows
one line, only from the banner rung down, naming the certificate's *role* and its
days and no machine. `/metrics` carries `holzkube_node_certificate_seconds` per
cluster, node, role and kind, negative once expired.

Talos keeps each of these certificates in a resource that also holds its private
key. holzkube-manager reads the resource and keeps the name and the dates; the
key is never copied out of the package that reads it. Workers are not read (they
have no etcd or Kubernetes API server and Talos renews their API certificate the
same way). Nothing here changes a node.

### Applying a configuration patch

The Config page plans first ("See what would change") and applies afterwards.
The plan remembers **which state of the node it read**: a fingerprint of the
configuration, called `base_digest`. When you press Apply, the daemon reads the
node once more, and if somebody changed it in between (another operator,
talosctl, an earlier apply of your own) **nothing is sent**. The page shows, in a
yellow box, one sentence saying what changed, with paths and without values, and
Apply is locked. You plan again ("See what would change again" plans the text
that is in the box) and see what your patch does to the current configuration.

Apply sends **the text the preview was made from**. If you edit the box after
planning, the page says so, and the new text is applied only once you have seen
what it would change. A preview belongs to one node: choosing another node
removes it and keeps your draft.

There is no switch that applies anyway: whoever wants to overwrite plans again.
An apply of your own still refreshes the baseline of the drift detection; a
refused one leaves it alone. Two applies to one node run one after the other.
After a successful apply the same preview stays locked until you plan again,
since the apply has itself changed the node.

If you call the route from a script: this is a change in the alpha stage.
`base_digest` is required; plan first and send back what the plan gave.

**An apply waits its turn with the jobs.** While a job runs on the cluster -- an
upgrade, a reboot, a removal, a backup -- an apply is refused with "another job
is already running on this cluster", and while an apply runs, a job is refused
the same way. The apply shows up in the job list as `cluster.exclusive` for the
moment it takes. The same holds for an etcd restore and for removing an etcd
member. Without it, an upgrade rebooting one control-plane node and an apply in
reboot mode on a second could take two of three down at once.

**A reboot of a control-plane node asks etcd first.** An apply in mode `reboot`
or `auto` on a control-plane node asks the same health gate an upgrade asks
before each node, and is refused with its sentence when the cluster would not
survive losing that node now (an alarm, a member that does not answer, fewer
than three voters). A single-node cluster is the gate's exception, as in an
upgrade. `no-reboot`, `staged` and `try` do not reboot and do not ask. (From
Talos 1.14 `auto` never reboots either; it is still counted as if it might.)

**Apply modes, by Talos version.** The plan recommends a mode from the changed
paths and the node's version.

| Mode | Talos 1.12 and 1.13 | Talos 1.14 and later |
|---|---|---|
| `no-reboot` | applies now; the node refuses a change that needs a reboot | applies now and takes any change, including ones that wait for a boot without saying so |
| `try` | like `no-reboot`, then reverts | like `no-reboot`, then reverts |
| `staged` | written for the next boot | written for the next boot |
| `reboot` | applies and reboots | does not exist: apply `staged`, then restart the node |

`try` reverts after 60 seconds **in every case**, whether or not the node stayed
reachable, and there is nothing to confirm. It is a test: to keep the change,
plan again and apply it in `no-reboot` mode.

On every version a change under `machine.env` or `machine.files` takes effect at
a boot only. Most of `machine.features` is treated the same, and up to 1.13 so
are the udev rules. On 1.14 and later the screen recommends `staged` for these
and, once it has been applied, offers the node's power menu, whose **Restart**
empties the node, reboots it and brings it back.

**What it cannot do.**

- A change of nothing but a secret value is not refused and not turned back: it
  leaves the fingerprint as it was, and the apply carries the new value along.
- The window between reading and sending remains, because Talos has no
  precondition in its apply call. A change made by talosctl in those
  milliseconds is overwritten and is seen only by the drift detection
  afterwards.
- It is assumed, and not shown against a real node, that two readings without a
  change give the same fingerprint. A false alarm would be a refusal whose
  sentence says the form changed, without naming a setting.
- The fingerprint binds the node, not the patch text; the apply sends what is in
  the text field.
- After a restart of the daemon (the hourly update) the sentence no longer names
  the paths, because the earlier state is gone; the refusal stands.
- The plan reads only the first document, the fingerprint all of them.
- A second click on the same preview after a success is refused, and the page
  locks it already.

### Configuration drift

Nothing used to notice a change made to a node behind this installation's back:
the diff exists only while you patch. Now the active configuration of every node
is read and compared with a **baseline**, the configuration the node had when it
was last known to be right. A difference that nothing this installation did
explains is **drift**.

**What is read, and when.** Every node that exists and is not switched off, in
every cluster that is not switched off, a minute after start and then every
three hours, and once more, out of turn, after each apply this installation makes
(applying a configuration, a Kubernetes upgrade, a CA rotation). One node gets at
most 20 seconds, connection and read together. It is a read: a cluster adopted
read-only and `--dry-run` change nothing about it. Until a node has been read the
card says *not read yet*, never *fine*. A cluster that is only stopped, not
switched off, costs up to five seconds per node and pass, one after the other,
because each node has to fail to answer first.

**The baseline.** The first reading of a node creates it and says so; there is
nothing to differ from yet. After that it moves in two ways only: an apply made
by this installation (the expected configuration is noted as a digest before it
is sent, and becomes the baseline when a reading finds exactly that version on
the node), or you confirming a drift. How long a reading can still take a version
for your own apply depends on the mode. For `reboot` and `auto` it is
up to 24 hours after the apply, because the first reading after the restart may
only come with the next pass, which is three hours away. For `no-reboot` it is
15 minutes: it takes effect without a restart and the node is read right after.
A `staged` apply counts until it lands at the next boot, and a `try` apply never. After
that, the same version is a drift like any other. `settling` stays at 15
minutes for every mode: past that, any other version is a drift at once. The
baseline is the redacted, normalised configuration text, one file per node in
`config-baselines/` of the [data directory](#data-directory).

**What counts.** Every change in every document of the configuration, including
`machine.install.image`. There is no list of exceptions and no way to add one,
because the research found no path that Talos rewrites by itself (an assumption
checked against the documentation only). A false alarm on a node
nobody changed would be the first sign that the assumption is wrong, and is worth
reporting.

**The seven states.**

| State | What it says |
|---|---|
| `not-read` | not read since this daemon started; never counted as fine |
| `baseline-created` | the reading just now was the first, and is the baseline from here on |
| `ok` | the node has the baseline's configuration |
| `settling` | an apply from here is on its way; for up to 15 minutes a difference is expected |
| `drift` | the node differs and nothing here explains it; the only state with something to confirm |
| `unreadable` | the node could not be read; this says nothing about drift either way |
| `baseline-damaged` | the stored baseline cannot be trusted; nothing is compared with it and nothing overwrites it |

A node without a verdict (`not-read`, `unreadable`, `baseline-damaged`) is never
counted as matching anywhere: not on the card, not in the metrics.

**Where it shows.** The node page, the cluster card (a *Configuration* row) and
`/metrics` show a drift at once. The **banner** on every page waits until the
drift has gone 24 hours unconfirmed, counted from the start of the drift, which
is kept in the node's record and survives a restart, and not from the last
reading; it cannot be dismissed. An apply made by this installation that lands on
a node with an open drift does not end it: the start stays, the banner keeps
counting, the baseline is not moved, and the sentence says the state includes an
earlier change that was never confirmed. A drift ends by confirming it or by the
node going back to the baseline. After a restart the card says *not read yet*
until the first reading, a minute after start, and the banner is absent in that
time; the start of a running drift stays in the record and the banner comes back
with the first reading.

**Confirming.** *Confirm this configuration as the new baseline* on the node page
needs an admin and a fresh sign-in (the sudo window), and writes
`config.drift-confirm` to the audit archive with the node and the digest. It
confirms exactly the state you looked at: if the node changed again meanwhile
the answer is 409 and the page shows the new state. Nothing is changed on the
node. There is no reset to the baseline (a task of its own, later), no
comparison with sister nodes and none with a configuration generated from
secrets and patches.

**What it cannot see, each a known limitation.**

- A change of nothing but a **secret value**, such as a rotated token or a new
  key, is invisible, because every secret is replaced by the same constant before
  anything is compared or written; what shows is set against empty.
- Fields that the redaction does not know (`machine.files`, `machine.env`,
  `machine.install.extraKernelArgs`, `cluster.inlineManifests`,
  `EnvironmentConfig`, `EtcFileConfig`, `ExtensionServiceConfig`) are stored as
  the Config view shows them, so they sit **permanently** in `config-baselines/`
  (`0600` in a `0700` directory, verbatim in every backup of the data directory).
  That is the operator's decision, not an extra redaction. If you keep
  secrets in those fields, look at the files.
- An apply with a restart (`reboot`, `auto`) is recognised for up to 24 hours
  instead of 15 minutes, because the first reading after the restart may only
  come with the next pass. In that time the very same bytes, applied by somebody
  else, look like your own apply and show no drift. A drift that is already open
  and was never confirmed is not closed by such a landing either. The timing is
  only shown with stored records and a clock that is moved, not against a node
  that really restarts: the simulator applies every mode at once.
- A real node is only assumed to return what was sent after an apply. If it
  does not, an apply made here shows up as drift that you confirm, and nothing is
  hidden. The simulator the tests run against stages but has no `try` timer, and
  the drift rules for both are checked on stored records and not against a node.
- The reading is up to one pass old. A reading that lands in the roughly one
  minute a `try` apply is active sees the trial configuration and says drift
  until the next reading.
- Only the last state is kept, not a history of changes.
- The wall does not show drift; it is not part of this feature.
- A switched-off cluster or node is not read; its last reading stays, with its
  age.
- One damaged baseline file stops the removal of baselines of vanished machines
  until it is deleted (the state `baseline-damaged` names the file).
- The explanation of an unreadable machine on the node page can name its
  address or a path in the data directory; it is shown to operators and up, and
  the cluster list, which a reader may call, carries a fixed sentence instead.
- The comparison reads every document, but the Config view's **Plan** still only
  reads the first one, so a patch to another document shows an empty diff there.

**Repairs.** A damaged baseline is reported as `baseline-damaged`, with the name
of the file, and never overwritten. Deleting `config-baselines/<machine id>.json`
makes the next reading create a new baseline. A machine that is provisioned anew
starts with a new baseline: the job forgets the old one. Restoring an older
backup of the data directory brings older baselines back; changes since then show
as drift, and you confirm them. The directory and its schema are described under
[Data directory](#data-directory), including [going back from
schema 7](#schema-7-and-going-back).

**Metrics.** Four series, all derived from the last readings and never from a
node at scrape time:

- `holzkube_cluster_config_drift{cluster}`: 1 when any node has a known drift; 0
  only when **every** node of the cluster has a verdict and none differs; absent
  when part of the cluster is without a verdict and none of the rest differs.
- `holzkube_cluster_config_nodes_judged{cluster}`: how many nodes have a verdict,
  so an alert rule can see partial coverage.
- `holzkube_node_config_drift{cluster,node}`: 1 or 0, never 0 for a node that was
  not read.
- `holzkube_node_config_read_age_seconds{cluster,node}`: the age of the last good
  reading; absent for a node never read.

A node has a verdict when it is `ok`, `baseline-created` or `settling`, or has a
known drift.

### Growing and shrinking a cluster

Each cluster card answers **what can this cluster spare?** — which of its nodes
may be removed, and what adding one would actually buy. Nothing on it changes
anything: removing a node is that node's own action and adding one is
provisioning. What was missing was never a button.

The arithmetic is the reason it exists, and it goes wrong in a direction that
feels like caution. A majority of *n* is *n/2+1*, so **an even number of voting
members tolerates exactly what the odd number below it does**: four control-plane
nodes survive losing one, the same as three, and the fourth is paying for itself
and buying nothing. Two survive losing none — the same as one. The panel says
this in words, with the numbers, because an operator told "add two" and not why
will add one.

A control-plane node that cannot be removed says so with the reason the removal
route itself would give, including what to do instead. It is the same sentence
because it is produced by the same code: a screen with its own account of the
rule looks right until somebody clicks.

Two things this refuses that are worth naming:

- **the only etcd member.** Removing it does not make the cluster smaller, it
  ends it — no quorum left to rejoin, no member to add one through, and a
  restore from a snapshot as the only way back. To take that node out of
  service, reset it.
- **one of two.** The cluster stops accepting writes and the Kubernetes API
  stops with it. That one is recoverable by adding a control-plane node back.
- **a node it cannot find in etcd.** The removal looks for the node among etcd's
  members by hostname, by the address in the member's peer URL, and finally by
  asking the node's own etcd which member it is. When none of that answers and
  etcd lists a member no machine here accounts for, that member may be this
  node, and the removal refuses before anything changes instead of taking the
  node for one that already left etcd. Refresh the cluster and start it again.

A locked node is not removable either (a lock is somebody saying "not this one",
and a removal cannot walk past anything the way a rolling upgrade can), and the
reason they wrote is on the refusal.

`holzkubectl scale <cluster>` prints the same thing.

**Removing the node is a job.** *Remove from cluster* on a node's page asks you
to type its hostname, then runs as a job you can watch in the dialog and on the
Jobs page, with these steps: check the node answers; cordon and drain it;
*(control plane only)* leave etcd and wait for it to settle; wipe the node's
system disk; delete its Kubernetes node object; forget the node here. Only the
system disk is wiped, so the machine comes back in maintenance mode and can be
provisioned again; its other disks are left alone.

The drain comes first because Talos' own drain, inside the reset, gives up after
five minutes and goes on: a PodDisruptionBudget that holds a pod would protect
it for five minutes and then not at all.

- **A refusal is immediate.** If the cluster cannot spare the voter, you get the
  reason at once and no job exists. The same rule is checked again right before
  the node is told to leave etcd, because the job starts a moment after you
  clicked.
- **It holds the cluster, like any job.** Only one job runs on a cluster at a
  time, so a removal while an upgrade is running is refused until it finishes.
- **A budget that holds stops the removal before the node leaves etcd or is
  wiped.** The drain evicts, it never deletes, so every PodDisruptionBudget is
  honoured, and it asks again for up to ten minutes. Then the job fails in
  *drain the node* and names the budget and the pod. Nothing was wiped and the
  node has not left etcd, but the node is not untouched: the drain evicts every
  pod that may go before it reports the ones a budget holds, so pods it had
  already evicted stay evicted, and their controllers have started them on other
  nodes. The cordon the job set is taken back, or the job says it could not be
  and names `kubectl uncordon <name>`; a cordon that was already there stays.
  Nothing here forces a removal: there is no way past a budget except changing
  it or waiting for it. A node whose kubelet reports nothing is evicted but not
  waited for, because it could not finish shutting a pod down.
- **Pods nothing owns stop it too**, by name. Nothing would recreate such a pod,
  so the removal never evicts it: delete it or recreate it yourself, and start
  the removal again.
- **A cluster this product has no Kubernetes access to from the start** is
  removed without the cordon, the drain and the deletion of the node object, and
  the job says so in its steps. The same goes for a machine Kubernetes has no
  node for. A removal that had access when it cordoned and loses it on the way
  fails instead. In *drain the node*, before the wipe, nothing has been wiped
  and the job says what became of its cordon (see *What a failure leaves*); the
  node object stays, as it must for a machine that is still there. In *delete
  the Kubernetes node object*, after the wipe, it names
  `kubectl delete node <name>`. A
  Kubernetes that does not answer is different again: it stops the removal in
  the first step, before anything has changed.
- **It survives closing the dialog, the browser and a restart of the daemon.** It
  continues where it was: a node that already left etcd is not told to leave
  again, a drain that was interrupted carries on, and the settle wait is not
  waited twice. The one step it cannot check afterwards is the wipe. If the
  daemon is restarted exactly inside it, the job is **parked** and asks you to
  look at the node, because a second wipe is the one thing it must not do by
  guessing. A parked removal can be started again from the node's page: a node
  that is no longer an etcd member is not refused for the quorum it no longer
  counts in.
- **A removal or a Talos upgrade that was running while the daemon updated is
  parked** when that release changed its list of steps -- as the one that added
  the drain to a Talos upgrade did -- because the position the job had recorded
  no longer means what it did. Look at the node, then start it
  again.
- **What a failure leaves.** Before the wipe, the node was not wiped and is still
  listed here, and pods the drain had already evicted run elsewhere. When the
  failure is in *drain the node*, the cordon the job set is taken back, or the
  job says it could not be (for example when Kubernetes stopped answering after
  the cordon): then it says the node is still cordoned by this removal and names
  `kubectl uncordon <name>`. Every failure after a drain that finished keeps
  the cordon: *leave etcd* and *let etcd settle* for a control-plane node,
  *wipe the node* for any node. Such a node stays cordoned and drained: run the
  removal again, or `kubectl uncordon <name>` if you keep the node. A removal
  you cancel ends with its cordon still set, too. After the node
  left etcd, it stays out; run the removal again to finish it. After the wipe,
  the job deletes the Kubernetes node object under the name Kubernetes gave the
  node when the job cordoned it (or, if the node registered again under another
  name before the drain, the name it was drained under), so a machine that comes back in maintenance
  mode under another hostname or address still loses its object; with that name
  it never reports that there was nothing to delete, it fails and names
  `kubectl delete node <name>`. That also covers the API not answering any more
  or refusing the delete; the machine stays listed here until you forget it by
  hand.

A machine belongs to one cluster at a time. Adopting a cluster, adding a node
by address and provisioning all refuse a machine another stored cluster has,
whatever the node says about itself: forget the machine, or that cluster, first.

An address is only where a machine was last seen. Before a node is observed or
anything is done to it, it is asked for its UUID, and another machine at that
address is refused: the record shows "another machine answers at this address"
and nothing is filed under it or sent to it. Refreshing the cluster reads the
addresses again.

### Cluster templates

A cluster described in one file, with its nodes chosen by machine class rather
than listed by UUID, so the description survives a machine being replaced.

**Nothing applies a template.** The clusters screen says what a document would
mean for the machines this installation knows about — which machines each class
resolves to, and what does not add up — and building or changing a cluster is
still the provisioning and upgrade screens, one decision at a time. That is
deliberate: applying is provisioning, and provisioning has not yet run against
real hardware here.

An existing cluster can be exported as a template. The export lists its machines
by UUID rather than by class, because nothing here can know which of your labels
you meant as the *reason* a machine is in that cluster — guessing would give you
a file that quietly selects a different set later. Turning the list into a class
is one line, and it is yours to write.

## Reaching the cluster from the command line

Two files, from the cluster card:

- **talosconfig** — an admin client configuration for `talosctl`. It is rendered
  here from the stored secrets bundle and reaches no node, and the certificate in
  it is minted on demand rather than being the one holzkube-manager dials with:
  losing your copy does not affect this instance's access.
- **kubeconfig** — admin credentials for the cluster's Kubernetes, so `kubectl`
  works. Unlike the talosconfig it is rendered by a control-plane node and this
  is a passthrough, so it can fail when the cluster cannot be reached.

Both downloads are **recorded in the audit log**, and both ask for the password
again in the browser. What the kubeconfig hands over is `system:masters`, and
nothing here can take it back — rotating the cluster's Kubernetes CA is what withdraws it.

## holzkubectl — the command-line client

A second way to ask the same questions, for the times a terminal is what you
have: over SSH, in a pipeline, or on a machine with no browser.

It is a **client**, and that is the whole design. Every verdict it prints was
reached by the server and every sentence it shows about a refusal is the
server's own. There is no domain logic in it and there never will be: a second
implementation of a rule is a second thing to keep in step, and two that
disagree are worse than one of them not existing.

```
holzkubectl nodes                 every machine, across every cluster
holzkubectl clusters              the clusters this instance manages
holzkubectl jobs                  long-running operations and where they are
holzkubectl classes               the machine classes and what they name now
holzkubectl scale <cluster>       which of a cluster's nodes may be removed
holzkubectl renew-certificate <cluster>
                                  issue this installation a fresh admin
                                  certificate for the cluster
holzkubectl rotate-authority <cluster>
                                  print what rotating the cluster's Talos
                                  certificate authority would do; add
                                  --confirm <cluster-name> to do it
holzkubectl label <id> k=v ...    replace a machine's labels (none clears them)
holzkubectl template plan <file>  what a cluster template would mean
holzkubectl template export <id>  write a cluster down as a template
holzkubectl kubeconfig <cluster>  admin credentials for the cluster's Kubernetes
holzkubectl talosconfig <cluster> an admin talosconfig
holzkubectl version               this tool's version
```

Configuration is environment variables only — nothing to parse means nothing to
migrate, and a token in a config file is a token in a backup:

| Variable | |
| --- | --- |
| `HOLZKUBE_URL` | `https://holzkube.example:8443` |
| `HOLZKUBE_TOKEN` | a service-account token, from **Settings → Accounts**. Shown once. |
| `HOLZKUBE_FINGERPRINT` | the server's TLS certificate as SHA-256 hex. Optional, and how you reach an instance using its own generated certificate. |
| `HOLZKUBE_TIMEOUT` | how long one request may take. Default `30s`. |

```console
$ export HOLZKUBE_URL=https://holzkube.example:8443
$ export HOLZKUBE_TOKEN=hkm_...
$ holzkubectl nodes
HOST   STATE             ROLE          ADDRESS      TALOS    CLUSTER  LABELS
cp-1   running           controlplane  10.0.0.11    v1.13.9  prod     rack=b
w-3    running (locked)  worker        10.0.0.31    v1.13.9  prod     rack=c
w-4    unknown           worker        (the node has not answered since 09:14)
```

A reading that is not available prints its reason in brackets rather than a
blank. That is the API's `Field[T]` read model reaching the terminal intact: a
node that has not answered has an address that is *unknown*, which is not the
same statement as a node with no address.

Text from the server is printed with its control characters replaced by `?`: a
node chooses its own hostname, and a terminal would obey an escape sequence or a
newline in it. The same goes for refusals and for the `kubeconfig`, `talosconfig`
and template files, which keep their line breaks and tabs. `--json` prints the
server's answer byte for byte, so treat it as data rather than reading it in a
terminal.

**A token, and never a password.** A CLI that took a password would be a second
sign-in path holding a session, and sessions are for browsers: they are ambient,
they are what the CSRF checks and the re-authentication window exist against,
and none of that machinery means anything on a terminal. A token is put on each
request deliberately, is per account, is rotatable, and every use of it is in
the audit archive under that account's name. A token account carries a role like
any other, so a reader's token can read and cannot reboot.

**There is deliberately no flag that skips certificate verification.** This
product pins *node* certificates by fingerprint rather than skipping the check,
 and a tool that took the shortcut it denies its own transport would be
telling you two different things about one risk. `HOLZKUBE_FINGERPRINT` is the
supported way to reach a self-signed instance: the chain cannot be checked
because there is no authority to check it against, but the identity still is,
and by a stronger check than a chain gives.

Add `--json` to any read and the server's bytes come through unchanged, so a
script never depends on this tool's formatting.

`holzkubectl template plan` exits non-zero when the plan has problems, and still
prints them — an exit code that swallowed the reasons would make it worse than
silence.

## One screen for the IT office

`/wall` is a single page meant for a large screen: every node and every workload
as a tile, how full the cluster is, and the most recent warnings. No navigation,
no sidebar, nothing to click — it answers one question, and it has to answer it in
the second somebody glances up.

**It never scrolls.** A screen nobody touches cannot show what is below the fold,
so the tiles shrink to fit. Past the point where the names would be unreadable
from across a room it shows how many there are and draws the ones that are not
fine, which is a true answer at any size — unlike a grid that stops silently at
the bottom edge.

**It says how old its answer is, always**, and dims when that answer is more than
a few refreshes old. A wall that cannot go stale lies during exactly the incident
it exists for: a daemon that died at two leaves a confident green screen up all
night. A failed refresh keeps the last answer on screen with its age visible,
rather than blanking — the state a moment ago, labelled, beats nothing.

**Five colours, not two.** A CronJob between runs is not an outage; something you
stopped on purpose is not broken; and a node nobody is hearing from is never
green. Those three are what a green-and-red wall gets wrong, and the third one is
the case the screen exists for.

**A wall link is what you leave it open on.** Make one under Settings, open it on
the screen once and bookmark it. It is long-lived, so the screen keeps answering
after a session would have expired, and it is revocable, so the screen is turned
off from across the building when it comes down.

A link belongs to one cluster, chosen when it is made, and shows no other. A
link made by an earlier version names no cluster and **no longer opens
anything**: the list under Settings marks it, so revoke it, make a new one and
open that on the screen.

The link opens the wall and nothing else. Not a role, not a session: one named
route in the route table accepts it, which is a property you can check by reading
that table rather than one you have to reason about. It reads, it can never
change anything, and it cannot see the audit archive, a Secret's key names or a
cluster's configuration.

It is shown once — only its hash is kept — and it needs a label, because the
question a revocation asks is *which screen was this*. The list says when each
was last used, which answers the other one: is it still on a wall?

**The machine holzkube-manager runs on is the first tile under Nodes**, marked
"manager" with its state's short reason: "healthy", the first crossed line, or
"not readable". A full filesystem is named there as "/" or "data directory",
never by the path it is mounted at. It is not one of the cluster's nodes and is not counted in the
headline. The tile comes from the daemon's last 15-second sample rather than a
fresh read, so it may trail the Host page by up to one interval, and it turns
grey when that sample is more than 45 seconds old: a sampler that stopped is
not a host that is fine. The wall shows the name and state only; a wall link
still cannot open the Host page.

## Kubernetes itself

For a long time the product managed machines and left the cluster running on
them to `kubectl`. It now speaks to the cluster's own API server as well, with
[client-go], and the screen under **Kubernetes** shows what the cluster says
about itself: the API server's version, its nodes, its pods, its deployments and
its namespaces.

**How it authenticates, and what it deliberately does not do.** It mints itself a
client certificate from the Kubernetes authority in the cluster's stored bundle —
common name `holzkube-manager`, one hour, never written to disk. It does not reuse
the admin kubeconfig Talos hands out, and the reason is your cluster's audit log:
that log records the common name, and a product acting as `admin` would make the
log say nothing about who acted. A cluster whose bundle carries no Kubernetes
authority is still fully manageable over the Talos API; the Kubernetes screen
says so instead of showing an empty list.

**Kubernetes's view and the inventory's are allowed to disagree, and where they
do, that is the information.** The inventory knows what the machine API says
about a machine. This knows whether the kubelet registered, what the scheduler
will do with the node, and whether somebody cordoned it.

**An API server that does not answer is not a cluster with no pods.** Every read
on this screen distinguishes "the cluster said" from "the cluster could not be
asked", for the reason the inventory learnt the hard way: an empty screen
is a claim.

### Node scheduling: cordon and drain

Cordoning stops the scheduler placing anything new on a node; uncordoning undoes
it completely. Draining cordons and then moves what would move, and it comes back
as a job, because it waits out each pod's termination grace period and can take
minutes.

**A drain evicts rather than deletes.** Eviction is the request a
PodDisruptionBudget can refuse — and when one does, the answer names the pod and
the budget instead of retrying past it. Deleting the pods directly would ignore
the budget the cluster's owner wrote down.

**Two decisions the drain refuses to take for you**, the same two `kubectl`
refuses:

- a pod no controller owns is **gone** once it is evicted, not moved. It needs
  `force` said out loud.
- a pod with an `emptyDir` loses that data when it moves. It needs
  `delete_local_data`.

Pods a DaemonSet owns and mirror pods are reported and not evicted: they come
straight back on the same node, which is what they are for.

This closes a gap the product had been papering over with a sentence. Removing a
node from a cluster now cordons and drains it itself, before the node leaves etcd
or is wiped, and the upgrade of a worker checks that the cluster can spare it before
the node is touched (see the paragraph on workers under *Upgrades and
SecureBoot*).

### Pods and deployments

**"Restart this pod"** deletes it so its controller makes another. Kubernetes has
no restart verb, and those two are the same operation only while a controller
exists — so a pod nothing owns is **refused**, by name, rather than deleted
because somebody clicked a word.

**Scaling and rolling are different operations** and the screen keeps them apart.
Scaling changes how many pods there are, through the same scale subresource
`kubectl scale` uses; zero is a real answer and is how a workload is switched off.
A rollout restart annotates the pod template, which makes the deployment
controller replace the pods under its own surge, `maxUnavailable` and readiness
probes — so the workload stays up. Deleting a deployment's pods one at a time
would take it down, and that is why both buttons exist.

### Applying a manifest

Paste a manifest, press **Plan**, read what it would do, then **Apply**. Several
documents separated by `---` are fine. The form is an admin's (see
[Accounts and roles](#accounts-and-roles)): a manifest can grant anything in the
cluster, including the role that grants everything.

**The plan is not a courtesy, and Apply stays disabled until there is one for
exactly the text in the box.** Editing the manifest throws the plan away: a plan
for a document you have since changed is worse than no plan, because it is a
reassuring description of something else.

**`create` and `update` come from asking the cluster**, one object at a time. They
cannot be read off a manifest — it looks identical either way, which is exactly
why you cannot tell from the text which of your objects already exist.

**A kind's resource and scope come from the cluster's own discovery**, so a
`CustomResourceDefinition` your cluster has installed works here without this
product having heard of it. A kind the cluster does not have is named in a
warning rather than buried in a discovery error. A namespaced object that names no
namespace is warned about, with the namespace it would land in.

**Server-side apply, under this product's own field manager**
(`holzkube-manager`), so `kubectl get -o yaml --show-managed-fields` can tell you
what this product set. When another field manager owns a field your manifest sets,
the API server answers with a conflict and **this product reports it instead of
forcing past it**: forcing takes the value away from whatever is managing it —
usually a controller that will set it back — which is a fight a management product
must not pick on your behalf. `force` is never sent.

**It does not delete, and there is no `--prune`.** Pruning decides what to remove
by comparing against a previous apply, and getting that wrong deletes things
nobody asked about. Removing an object is a separate operation and is not built.

An apply of several objects **attempts all of them** and reports each one: an
apply of ten where the sixth conflicts has changed five things, and a single
"failed" would leave you guessing which five. At most 256 objects per manifest,
and at most 1 MiB.

### Whose name your cluster sees

By default every Kubernetes request this product makes arrives as
`holzkube-manager`, in `system:masters`. Your cluster's audit log records that
name — so it says *this product* scaled a deployment, for every operator, for
ever, and cannot answer the one question an audit log exists for. And
`system:masters` bypasses RBAC entirely, so your cluster cannot express "this
person may restart pods in `web` and nothing else".

On the Kubernetes screen, **Who this acts as** changes that. Give it the name
your API server knows you by — for OIDC usually your email, with whatever
`--oidc-username-prefix` adds — and requests carry it as an impersonation header.
The API server then records both: this product as the impersonator, you as the
actor, and RBAC decides what you may do.

**Nothing is stored before the cluster has been asked.** The panel runs an access
review for every permission this product issues, as that identity, and shows the
cluster's own verdicts. A name your RBAC has never heard of would otherwise break
every Kubernetes screen at once, and look like the product is broken rather than
like a setting is wrong.

**A refusal is never retried as the administrator.** That is what makes this worth
having rather than decorative: with a fallback, every request would succeed either
way and your RBAC would decide nothing. A refused screen stays refused and says
whose refusal it was. You can always go back to this product's own certificate
with one button.

### What runs, and what is beside it

The Kubernetes screen lists **every** workload kind, not only Deployments: your
storage layer is a DaemonSet, your database a StatefulSet, your backup a CronJob,
and a list without them shows a cluster nobody runs. The numbers mean different
things per kind and are not flattened into one — a DaemonSet's size is how many
nodes match, a CronJob has no pods at all between runs, and "0 of 0 ready" would
report a schedule as an outage. What a kind cannot do is not offered: a DaemonSet
gets no replica field, a Job no roll button.

Beside them: **ConfigMaps, Secrets, persistent volume claims, Ingresses,
autoscalers and disruption budgets**. Each answers a question the workload list
cannot — where the setting lives, whether a URL reaches the cluster, why a claim
is Pending, why a replica count goes back after you scale by hand, why a drain
refuses. The ones that are the *reason* something is stuck come first.

**A disruption budget allowing nothing is not a fault.** With one copy, taking it
down *is* the outage, so the budget allows nothing — that is every single-replica
database in every cluster, and marking them all would be a warning nobody reads.
The screen says what a drain will do instead, and marks only a budget that is not
met: a pod is already missing, and a drain will be refused on top of that.

Secrets are listed and never read: their names and key names answer "does this
namespace have the pull secret", and their values appear nowhere, because base64
is not encryption.

**Removing an object** asks you to type its name. It is the only thing here that
doing again does not undo, and the rows look alike. Deleting a Namespace is
refused outright — it removes everything inside it and nothing stops it once it
starts. Deleting a CustomResourceDefinition removes every object of its kind
across the cluster, so the API allows it to admins only.

### Why a node will not take a pod

Every node has a **Why?** button. The pod's own events say `0/2 nodes are
available`, which names no node; this says which and why.

**Taints**, with what each does in words — `NoSchedule` keeps new pods off,
`NoExecute` evicts the ones already there, and those are different days. The
control-plane taint is marked ordinary rather than presented as a finding, because
every Talos control-plane node has one.

**Conditions**, with the inversion handled: `Ready` is bad when it is False, a
pressure is bad when it is True.

**Room left**, which is allocatable minus what pods **requested** — what the
scheduler reserves, not what anything uses. A node at 5% CPU can have no room. The
screen says that rather than leaving it to be inferred.

### What is being used

Separately, and only if you have installed metrics-server: Talos does not ship
one. Without it the screen says nobody is collecting this, which is not the same
as usage being zero. A pod's usage is summed across its containers, the way
`kubectl top` shows it.

### Running a command in a container

From a pod's **Why?** panel. It is not a terminal and does not pretend to be one:
a program and its arguments run once and the output comes back.

Four things make this something a management product can offer at all. It is
**not a shell** — `sh -c "…"` is refused, because an archive holding `sh -lc` and
one opaque argument cannot say what happened. **The command is the event**: every
argument is kept in the audit archive, which is only possible because of the
first. It **runs as you**, and is refused outright unless the cluster has an
identity set — never falling back to this product's own certificate. And it is
**bounded**: thirty seconds, 256 KiB, nothing left open.

There is deliberately **no port-forward**. Reading from a service already works
through the service proxy, and a forward would mean this daemon holding a
listener whose authentication story is nobody's. If you need one, you have
`kubectl`.

### Why a pod is broken

Every pod on the Kubernetes screen has a **Why?** button, and it answers in the
order the question is actually asked: which container failed and how it ended,
its log, and what the cluster reported about it.

**The log opens on the run that already crashed.** A pod in `CrashLoopBackOff`
is, at the moment you look at it, waiting to start again — its current container
has printed nothing. Everything that explains the crash belongs to the run that
ended, and Kubernetes keeps exactly one of those. A log view without that answers
every crash loop with an empty box.

**A container's ending is put in words.** Exit code 137 is a memory limit, 1 is a
throw, `ImagePullBackOff` never started; those are different days of work and the
pod's own summary cannot tell them apart. A container that asked for no CPU or
memory is named as one the scheduler places blind and the kubelet evicts first.

**Events are where "Pending" is explained**, and nowhere else: the pod says
nothing, and `0/2 nodes are available: insufficient cpu` says everything. They
are shown per pod and for the cluster, warnings first. An empty list always
carries the reason it is not a claim — a cluster forgets its events after about
an hour.

**Any object can be shown as YAML**, for the question the lists do not cover.
`managedFields` and the last-applied annotation are removed and the answer says
so, because an object silently missing fields is how somebody concludes a field
is not set when it is.

**A Secret is refused, not redacted.** Its `data` is base64 rather than
encryption, so rendering it would put the credential on the screen. Redacting was
the obvious alternative and is worse: it teaches that looking at Secrets here is
safe, and the first field it misses is a credential on a screen that promised it
was not.

**None of a log's content reaches the audit archive.** A log line is whatever the
workload printed — tokens, connection strings, personal data — and the archive is
kept forever, so a secret written there has no path that removes it. The archive
records that somebody read the log of a named pod, and nothing of what they read.

### Reaching a service

Pick a service, pick one of its ports, type a path, press **Fetch**. The answer
appears as text.

**It fetches; it does not host.** A workload's own content type is deliberately
thrown away and the body is shown as text in a code block — never rendered, never
in an iframe. Rendering it would put that pod's markup in this product's own
origin, the origin holding your session, so any pod in the cluster could script
this interface. What this is good for is `/healthz`, `/readyz`, `/metrics` or a
JSON endpoint; what it is not is a way to use a workload's web interface through
here.

**Only GET is ever sent.** The identity this product holds inside your cluster is
powerful, and a proxy that forwarded any method would let anyone with an operator
session drive any in-cluster API with it — an unauthenticated admin endpoint on
some pod included — while the audit log recorded "proxy" rather than what was done.

**It goes through the API server's proxy**, not a tunnel this daemon opens. Your
cluster's own authorisation decides whether this identity may reach that service,
and no new listener is opened anywhere.

**The archive records the port and the path in clear**, because "somebody read
`/healthz`" and "somebody read `/admin/users`" are different events. A response is
cut at 1 MiB, and the cut is reported rather than made quietly.

### Namespaces, quotas and the cluster's own kinds

A namespace has been a filter everywhere in this product. Two things about one are
findings in their own right, and both look like the workload's fault:

**Stuck in `Terminating`.** Something in it has a finalizer nothing will clear, so
the namespace hangs — for weeks — the name cannot be reused, and recreating it
fails with "already exists" while using it fails too. `kubectl get ns` shows the
word and nothing about what is holding it; the API server's own condition does, and
that is what the row carries.

**A full quota.** It is why the next pod is refused, and the refusal appears on the
*pod* as "exceeded quota" in a namespace whose quota nothing showed. Only the
resources actually full are named — a quota at 6Gi of 8Gi is ordinary, and naming
it would bury the one that matters.

**A compute quota with no LimitRange**, which refuses every pod that sets no
requests — not for being too big, but because the quota cannot account for a pod
that asked for nothing. The error says "must specify limits", which reads as the pod
being wrong. A quota that only counts objects does not do this, so it is not
warned about.

**The cluster's own kinds**, because its operators keep their state in them and
"what is a Longhorn Volume called here" is not answerable from a list of pods. A
definition the API server is not serving is marked: every manifest naming it is
refused, and nothing else in a cluster says so. Objects are not counted per kind —
that would be one request per definition, and a cluster can have two hundred.

### Who may do what

`kubectl get rolebindings` gives a list of names. Every question somebody has
about RBAC is whether an arrangement *works*, and RBAC has **no referential
integrity** — deliberately, so that a binding can be written before its role. So
nothing in a cluster will tell them:

**A binding naming a role that is not there grants nothing at all**, and looks
exactly like one that grants everything it was written for. Same for a binding
naming a service account that was never created, or was deleted with the binding
left behind. Both are marked, and the screen says why RBAC permits it — otherwise
the finding reads like a bug in the cluster.

**Who is an administrator is not a field.** It is worked out from the rules: every
subject that reaches wildcard verbs on wildcard resources through some binding.
Looking for the name `cluster-admin` would miss every hand-written role with the
same power under a name nobody recognises, which is the usual way somebody grants
it by accident.

**One rule has to carry all three wildcards.** "`*` verbs on configmaps" and "get
on `*`" are both ordinary, and a check that added them together would report half
the cluster's built-in roles as administrative — a warning everybody sees is a
warning nobody reads.

**A subject is only marked missing when it can be checked.** A User or a Group
lives in the identity provider and no cluster has a list of them; marking those
would teach that the marking is noise.

**What runs as which service account**, because a pod runs as one and finding out
otherwise means reading every binding in the cluster. The `default` account
matters most: every pod naming none runs as it, so a permission granted there
reaches things nobody intended.

**The seventy roles Kubernetes ships fold away** behind a button rather than being
filtered out, so the screen can still answer "does this cluster have the standard
roles".

Nothing on this screen writes. A wrong RBAC change locks the operator, and this
daemon, out of the cluster.

### Storage

The claim list was one half of a two-sided arrangement, and the half that cannot
answer the questions storage raises. Each row here carries something no claim
knows.

**Whether deleting it destroys the data.** That is the *volume's* reclaim policy,
and the screen says what happens — "data kept" or "data destroyed" — rather than
printing `Retain` and `Delete` under a heading nobody reads.

**Who is using it.** Every running pod that mounts the claim. A finished pod is
left out: it mounts nothing any more, and counting it is how somebody decides a
claim is in use when it is not. A bound claim nothing mounts says so, because that
is storage being paid for and not used.

**Why a claim is Pending.** The claim's own events say "unbound immediate
PersistentVolumeClaim", which states what somebody already knows. Two of the three
real causes are not faults at all: a class that waits for a consumer is working as
configured, and a claim with no class is waiting for the default one. The third —
a class name that does not exist in the cluster — will never be provisioned, and
no amount of waiting changes that.

**A volume whose claim is gone and whose data is not.** `Released` is invisible in
every namespace view, counts against nothing, and is the commonest way a cluster
quietly fills its storage backend. It is also, sometimes, exactly the data
somebody needs back, so both readings are on the row.

**A capacity is what was provisioned, never how full the filesystem is.** Nothing
in the Kubernetes API reports the second; only something running inside the pod
can.

Nothing on this screen deletes. Deleting a `Retain` volume is how data goes for
good, and the object-delete route already does it for anybody who means it, with
the name typed out.

### Networking

**A Service with nothing behind it is the commonest broken thing in Kubernetes,
and it looks completely healthy in every list** — name, type, ClusterIP, ports all
present, every connection to it refused instantly, and the workload that calls it
reporting a connection error that looks like its own fault. This screen counts
what is actually behind each Service and puts the broken ones first, naming the
selector that matches nothing.

**Both endpoint numbers are shown**, because an unready endpoint is not in the
load balancer at all: three endpoints of which none are ready serves nothing while
looking better than having none.

**A plain ClusterIP says "inside only"**, which is the answer to "why can I not
reach this from my laptop". A LoadBalancer with no address says it is waiting for
one — Talos ships no load-balancer controller, so that is the ordinary state here
rather than a fault.

**The namespaces with no NetworkPolicy are listed by name.** A namespace without
one accepts traffic from every pod in the cluster. That is Kubernetes's default
and plenty of clusters run that way on purpose, but it is invisible, and "we have
policies" is usually believed about a cluster where two namespaces have them and
eleven do not.

**A policy that matches no pod is marked broken**, because somebody believes it is
protecting something. And an empty pod selector means *every* pod in the
namespace, which is the opposite of how an empty filter reads everywhere else, so
it is written out in words.

Nothing on this screen writes. A NetworkPolicy applied wrongly cuts a cluster off
from itself, including from whatever this daemon needs to reach it.

### How full the cluster is

Three levels of the same question, on one screen: the cluster's totals, each
node's, and each pod's own reservation.

**This is not the same number as usage, and neither replaces the other.** Usage
needs a metrics-server and Talos ships none, so the usage panel usually says —
correctly — that nobody is collecting it. That is a true answer that reads exactly
like nothing, which is how an operator came to report seeing no resource
information at all.

So the figure every cluster has is here too: **allocatable against what the pods
requested**. It is the scheduler's own arithmetic, so it is also what decides
whether the next pod starts. A cluster at 90% requested and 5% used is
over-reserved and will refuse work it could do; one at 20% requested and 95% used
is about to fall over while looking empty. Those are opposite repairs.

**A node that has reported nothing says so**, rather than appearing as a node with
all its room free. **A cordoned or unready node is left out of the cluster
totals** — nothing new will be placed there — **and its pods are not**, because
they are still on it. The screen says which nodes those were.

### Stopping and starting a service

**Stopping a pod is not something Kubernetes has.** Delete one and its controller
makes another within seconds; that is the whole point of a controller, and it is
why the restart button works at all. So **Stop** tells the controller to want
none, and a pod nothing owns is refused with that said rather than deleted and
the deletion called a stop.

**Starting again restores the count it was running.** Scaling to zero throws that
number away, so it is written onto the workload as an annotation before the scale
— and the screen shows what a start would bring back *before* anybody presses it.
A three-replica service therefore comes back as three, instead of silently as one.
Where nothing recorded the count — something else scaled it down — the screen says
that too, and a start runs one.

A **CronJob** or **Job** stops by being suspended, which for them is exactly what
stopping means: the schedule is kept and nothing runs. A **DaemonSet** has no
stop, and the refusal says what to do instead — cordon or drain the nodes.

### Clearing out what is finished

A nightly CronJob leaves a finished Job and its pod behind every night. Each
rollout leaves the previous ReplicaSet at zero replicas so it can be rolled back
to, and the one before that. None of it runs, none of it reserves anything, and
all of it makes every list harder to read.

**The button does not delete.** It asks what *would* be removed and shows the list
with a reason on every row; a second press on that list removes it. The list is
sent back as it was shown rather than recomputed, because between the two a
CronJob can run, and nobody should lose something they never saw in what they
approved.

**What is deliberately left alone:** a pod that is Pending, Running or Unknown —
Unknown especially, since it means a node stopped reporting rather than that the
pod stopped; the newest ReplicaSet of a Deployment, which is the way back; a Job
a CronJob still owns, which is that CronJob's own history; and anything younger
than an hour, because its logs go with it and somebody may be reading them.

**Images are not in that list, and cannot be.** The Talos machine API can list the
images on a node and has no delete — image removal is the kubelet's own garbage
collection, which runs when the disk fills. The screen says so instead of
offering a button that would do nothing.

[client-go]: https://github.com/kubernetes/client-go

## What this product does not do

Operations it performs half of, said here because a product that does the first
half silently is a product whose operator finds out during the incident.

### It rotates a cluster's authority and has never proven it on hardware

**Renewing** this installation's own certificate is the easy half, and it is
built: each cluster card has a button that issues a fresh admin certificate from
the cluster's own Talos certificate authority, which this installation already
holds — see *Certificates* below. It touches no node, because a node trusts the
authority rather than any one certificate issued from it.

**Rotating the authority** changes what every node trusts, so it is an Admin's
alone, like every change of a certificate authority. It is built
too — as a job, in four passes, in this order:

1. every node accepts the new authority as well as the one it uses now,
2. every node starts issuing from the new authority,
3. holzkube-manager takes a certificate from the new authority and proves it
   against a node before keeping it,
4. every node stops accepting the old authority.

Between the passes the cluster trusts two authorities, which is a working state,
so an interrupted rotation is continued rather than restarted: the authority
being moved to is stored, every pass has a read-only check beside it, and the
job says which pass it was on. Getting the order wrong is what leaves a cluster
that trusts nobody, so the order is enforced in two places — the sequence of the
passes, and a refusal in each pass that reads the node's own configuration
first.

**The refusal that matters: every node in the cluster has to answer.** It is
checked after pass 1 and before pass 2, the last moment at which stopping costs
nothing. A node that misses pass 1 refuses the certificate every other node
accepts after pass 2, and nothing afterwards can repair it — reaching it would
need the credential it no longer accepts. So a node that is merely switched off
stops the rotation, which is the opposite of what a rolling upgrade does with a
locked node, and for the opposite reason.

**What is not proven: that a real cluster survives it.** Every pass is measured
against the simulator, which was taught for this to adopt an applied
configuration as its active one and to derive its TLS from it — which client
authorities it accepts, and who issued its own certificate. That makes the
mechanism and every refusal measurable. It does not make this a claim about your
hardware, and the dialog says so before you type the cluster's name. It counts
as unproven until a rotation has run on real metal.

**The Kubernetes authority is not rotated.** Talos keeps the two apart.
Rotating the Kubernetes authority through machine configuration alone would
leave every kubelet holding a certificate from an authority the API server no
longer has, so it is refused rather than half done. `talosctl rotate-ca
--kubernetes` is the tool for that one.

If a rotation happened outside this tool, this installation's stored authority
is the old one: adopt the cluster again with a fresh talosconfig. Renewing here
refuses until you do, and the refusal says so: *"the certificate authority in
this installation's store is no longer the one the cluster trusts."*

### Restoring etcd: the automated restore, or by hand

The upgrades screen takes a snapshot through the etcd API — a consistent
point-in-time copy, which needs a quorum, so a cluster that has lost one cannot
produce it. What is left on such a cluster is a copy of a member's own etcd data
directory, taken off the node; that is a different thing and the screen says so.

Talos restores a snapshot **only onto empty etcd**, so every control-plane node
has to lose its etcd data first. **That destroys everything on each control-plane
node's `EPHEMERAL` partition: etcd, container images, logs, and the local data of
workloads running there.** `STATE` (the node's configuration and identity) and
user disks are not touched. A node with etcd on a volume of its own has that
`ETCD` volume wiped as well.

**The automated restore** is for administrators:

1. Upload the snapshot. Before any node is touched it is read through: the
   database has to be whole, a hash has to match, and the Kubernetes certificate
   authority in it is compared with this cluster's. A snapshot of another
   cluster is refused; one of this cluster from before its authority was
   replaced can be accepted on purpose. A database that names no authority is
   accepted with a warning. Only for a copy of a data directory, which carries
   no hash, waive the hash check. Which file was taken in, and what was waived,
   is in the audit log.
2. Pick the node that restores it and read the plan: the nodes that will be
   wiped, the warnings, and the points to acknowledge. An etcd member the
   snapshot lists and the inventory does not is one: it is gone for good, or it
   has to be added first.
3. Acknowledge each point, type the cluster's name and start. The confirmation
   is good once, for exactly that snapshot, those nodes and those points.

The job holds the cluster. It refuses to start wiping unless every control-plane
node answers and is the machine the inventory says it is, neither it nor the
cluster is locked, no machine of the cluster is of unknown role, and no
control-plane node or running etcd member is known that is not in the list.

**If etcd still answers on any node, the cluster may be healthy.** The plan says
so, and a copy of the etcd of now is taken before anything is wiped. It is kept
with the cluster's snapshots as *before a restore* (the newest two) and can be
downloaded there. If etcd answers and no copy can be taken, nothing is wiped.

It then resets the nodes, waits until each has rebooted and reports empty etcd,
sends the snapshot to the one node, and waits until every control-plane node is
a healthy member again. Workers are not touched. It is refused on a `--dry-run`
instance. Only an administrator can cancel it, and not between the wipe and the
sending of the snapshot.

When it stops half way, the job says what state the cluster is in and what to do
next. Before the snapshot was sent, starting again with the same snapshot is the
answer; only nodes that still have etcd data are wiped. If holzkube-manager
restarts before anything was wiped, the job stops and has to be confirmed again.
**Once a recovery has been sent, nothing is wiped again**, because the node may
still be restoring in the background. Starting again only sends the snapshot,
only to the same node, and only once that node has rebooted or the earlier
recovery has had its time. If the other control-plane nodes have not joined the
restored one, reboot them. If a node has data again and you have looked and
decided that the cluster is to be wiped anyway, say so with *Settle* on the same
screen.

The uploaded snapshot is removed when the restore succeeds, and with the
cluster when the cluster is forgotten.

It has been tried against the simulator this repository carries, not yet against
real hardware.

**By hand**, onto a node that is already empty:

1. Have the snapshot file off the cluster, and check it is the one you want.
2. Wipe the `EPHEMERAL` partition of **every** control-plane node. With
   `talosctl`, for each node:

       talosctl -n <node> reset --graceful=false --reboot --system-labels-to-wipe=EPHEMERAL

   A node with etcd on a separate `ETCD` volume needs `ETCD` named as well.
3. When the nodes are back, restore the snapshot onto one of them.
4. The other control-plane nodes join it by themselves. Check the etcd members:
   the node restores in the background, so a successful answer only says the
   request was accepted.

The restore by hand is deliberately narrow:

- **It runs on one control-plane node**, named in the request, and the typed
  confirmation is that node's own id rather than a word. Every other
  confirmation in this product asks "did you mean to do this"; this one asks
  "did you mean to do it *here*", because a restore aimed at the wrong
  control-plane node makes that node's data the cluster's and discards the rest.
- **It does not look at the other nodes.** Only the chosen node's etcd data is
  checked. Restoring onto a wiped node while the others still run the old etcd
  makes two clusters out of one, so wipe all of them first.
- **Uploading and recovering are two calls.** The snapshot is uploaded first and
  changes nothing; etcd is only started by the bootstrap that follows. A failure
  message says which of the two places you are standing in — "restore failed"
  does not.
- **The integrity check is on unless you turn it off.** A snapshot taken through
  the etcd API carries a hash. A copy of a data directory does not, which is
  exactly what you have on a cluster that had already lost quorum, so the flag
  exists — and turning it on for an API snapshot skips the one check that would
  have caught a truncated upload.

Everything written since the snapshot was taken is gone. Keep the file
somewhere that survives the cluster.

### It verifies upgrades and does not undo them

Every upgrade is verified by asking the node afterwards: the version that
was installed, the schematic that was installed, and whether the node's own
services are running. "The API said OK" is not accepted as proof, and a node
that comes back on the right version with its extensions gone is caught by that
check rather than by somebody noticing weeks later.

What the check hands you is a broken node and a precise sentence about why.
**holzkube-manager does not undo an upgrade.** Talos installs to one of two
boot partitions and keeps the previous installation on the other, and `talosctl
rollback` against that node boots it — per node, and only until that node is
upgraded again. It undoes the Talos version and nothing else: a Kubernetes
upgrade, and anything etcd did while the node was on the new version, are not
affected.

Every failed verification says so in its own message, because the job screen
renders a step's detail verbatim and that message is the screen at the moment
it matters.

**Each node's step reads what the node runs before it installs anything**, and
that matters most after a restart of the daemon in the middle of a run. A node
already on the target is not installed or rebooted again: the step waits for
its services and verifies it. A node already *past* the target -- moved by hand
while the job sat unfinished, or a data directory restored from an older backup
-- is never downgraded: the step fails with a sentence that names both versions,
and a new run is planned from what the cluster runs now. The Kubernetes
upgrade does the same with the kubelet's version and with the API server,
controller manager and scheduler: a component past the target on any
control-plane node stops its step before any node is changed, and one already on
the target is only waited for. kube-proxy is read from its DaemonSet: one past
the target stops the kube-proxy step before the DaemonSet or any node's
configuration is changed. An image pinned by digest names no version, and a
kube-proxy that cannot be read (no Kubernetes access, an API server that does
not answer) says nothing about its version, so both are moved as before.

### It applies manifests and has never done so against a real cluster

Every part of the manifest path is measured — discovery, both scopes, the
create-versus-update decision, a conflict reported rather than forced, and four
deliberately reinstated faults that each turned the tests red. All of it against
an in-process API server this repository ships (`internal/kubesim`), which serves
real Kubernetes JSON over real TLS with a real client certificate.

What that fake does not have: the `managedFields` bookkeeping a real API server
keeps, admission webhooks, and kinds from groups beyond `core/v1` and `apps/v1`.
The mechanism and the refusals are proven; your cluster's reaction to your
manifest is not, and that stays unproven until a manifest has been applied
through this product against real hardware.

The worst case is bounded by one decision: `force` is never sent. So an apply that
meets something it does not own fails and says so, rather than taking a field away
from the controller that owns it.

## On a phone

The whole interface is meant to be used from a phone, and that is a measured
property rather than a hope: `web/scripts/layout-audit.mjs` drives every screen
at 390px and at 1280px in a real browser, against real rows, and fails the build
on three things — an element past the right edge with nothing to scroll, a
control smaller than 44px, and a table wider than the screen.

**Below 768px a table is not a table.** Rows you act on — nodes, pods,
deployments, clusters, accounts — become cards: the name on top, the figures as
labelled values, and the buttons underneath the name they act on. Rows you scan —
the audit archive, recent activity — become a compact list with the rest folded
away, and tapping one opens its detail.

The reason is not taste. A wide table on a phone scrolls sideways, and the first
column is what scrolls away first: you end up looking at a "Scale" field and a
"Roll pods" button with no way to see which deployment they belong to. An action
detached from its subject is a different and worse defect than an ugly layout,
and it is what this is built to prevent.

**44px is the minimum target below 768px.** WCAG 2.5.8 asks for 24; Apple and
Material name 44 for a finger, and a cluster screen gets read one-handed while
something is broken.

**The guard renders real rows, and that had to be fixed before any of this could
be believed.** It used to start a daemon with an empty data directory, so every
screen showed nothing and passed. The first run with data found eight tables
between 521 and 1027px wide and ten controls under 44px — all of which had been
there, passing, for as long as the guard had existed.

**It also drove eleven screens out of fourteen.** The node detail page was
missing, and so were `/setup` and `/login` — the first two anybody ever sees. Those
two were missing for an ordering reason rather than an oversight: the script
created an account and signed in before measuring anything, and after that
`/setup` no longer exists. It now runs three passes in the only order that works:
`/setup` against a fresh daemon, then `/login` with an account but no session,
then the rest signed in. The first run of the node detail page found fifteen
elements past the right edge with nothing to scroll.

**The list of screens is the router's, not a hand list.** The audit opens what
`web/scripts/layout-routes.json` names, and `src/layoutRoutes.test.ts` holds that
file to the router: every route the router has appears once, none that is gone
is still named, and every parameter has an example. That test runs before the
browser starts, so a new screen nobody added to the list fails the build with
the route's name, instead of passing because it was never opened. Today that is
27 routes.

**It also opens what only appears after a tap.** A screen can pass while the
menu or dialog behind one of its buttons does not, so the audit opens nine such
states and measures each on its own, at both widths: the navigation drawer,
What's new, the Power menu and its confirmation, the Reset dialog with its disk
rows, a select list, the sudo dialog, and `/host` with its actions available and
with one action's dialog open. Only the opened menu or dialog is measured, not
the page behind it. The first run with these states found seven controls under
44px, among them the close button every dialog shares.

**Disabled controls are measured too.** A button that is switched off becomes
usable without its layout changing, so a small one would reach the phone the
moment it is switched on. Skipping it would pass exactly the case that matters.

**The audit never carries anything out.** It opens, measures and closes, and
never confirms a dialog. Every request an opened state sends other than a read
is printed, and one that is answered as done (a 2xx to an action) fails the run.
It only ever talks to the daemon it started itself in a temporary directory.

**The desk width is held by how the sizes are written, not by a snapshot.**
Every phone size is a `max-md:` class, so it does not exist above 768px. That
was measured once when the phone sizes went in: the size and position of all
964 controls at 1280px, before and after, and none differed. A checked-in record
of the desk to compare every build against was rejected: every intended change
to the desk would have to rewrite it, and a record that gets regenerated without
being read guards nothing.

**The toast's dismiss button is held by a component test** instead, because
nothing in the running product raises a toast without first doing something.

## What's new

Every release has its notes in `internal/changelog/changelog.json`, and the app
shows them as one tab per release, newest on the left, the version this
instance runs marked with a green dot and selected when the screen opens.

**It opens by itself once per update.** The first time a browser meets a newer
version than the one it last showed, the screen opens on its own. Which version
a browser has shown is kept in that browser (local storage), not on the server:
a second browser or a phone shows it once more, and a browser that has never
shown any version learns the current one silently, because a fresh install has
nothing that is new to it. A development build, which no release describes,
never opens it.

**To read it again** use Settings, About, "What's new", or the version number at
the foot of the navigation. Older releases are the other tabs; the arrow keys,
Home and End move between them.

## Alerts

Every 30 seconds holzkube-manager looks at what it already knows and tells **one
webhook** when something starts needing attention, gets worse, or is fine again.
An administrator sets it up on the Alerts card in Settings. The card also shows
what is open now (with or without an address), how the last delivery went and the
recent events. No node is asked anything extra for it.

### What is reported

| Kind | Reported when | It has to last | Over when |
|---|---|---|---|
| `node-unreachable` | a node of a cluster stops answering (critical) | 5 minutes | it has answered for 2 minutes |
| `node-temperature` | a sensor of a node is past its own warning or critical line, the ones the node page draws | 30 minutes (warning), 5 minutes (critical) | it has stayed more than 3 °C below the warning line for 5 minutes |
| `node-disk` | a filesystem of a node is 80 % full (warning) or 90 % (critical) | 15 minutes | it has stayed below 75 % for 5 minutes |
| `host` | a temperature or a filesystem of the machine holzkube-manager runs on, by the same lines | as for a node | as for a node |
| `backup-overdue` | a cluster with a snapshot schedule has had no scheduled snapshot for twice the interval (warning) | no wait | a snapshot is on schedule again |
| `client-certificate` | the certificate this installation talks to a cluster with has 30 days left (warning), 7 or none (critical) | no wait | it has more time again, for instance after a renewal |
| `cluster-certificate` | an authority on the control planes has 30 days left (critical at 7), or an issued certificate 14 days (critical at 3) | no wait | it has more time again |
| `config-drift` | a node differs from its baseline (warning) | a day | it matches again, or you confirm the difference |

Each kind has its own switch on the card; all eight are on until you turn one
off.

### How a message comes about

- **One message per change, not one per check.** `attention` when something has
  lasted long enough, `worsened` when what was reported as a warning is critical
  now and has stayed so for as long as the table says for critical, `recovered`
  when it has been fine for long enough. A recovery is only sent for something
  that had been reported.
- What stays is not sent again, and there are no reminders: the card shows what
  is open. Getting better without being over says nothing, and the highest
  severity told is remembered, so a value swinging around a line is not news
  each time.
- What happens close together goes out in one document: at least 30 seconds lie
  between two, one names at most 20 events and the rest follow.
- **Not read is never fine.** A node that cannot be read keeps what was said
  about it, and a waiting time starts over. A sensor that is missing from a
  reading is treated the same way; after an hour of readings without it, it is
  dropped without an all-clear.
- While a job (an upgrade, say) is pending or running in a cluster,
  `node-unreachable` is held back for its nodes, and so it is while the cluster's
  client certificate has expired: then the certificate is the one thing to
  report.
- Only the nodes of a cluster are watched. A node or a cluster that is switched
  off reports nothing, and neither does a kind you switched off; what had been
  reported about it is dropped without an all-clear.

### Restarts and the first start

What the receiver was told is kept in `alerting/state.json` in the [data
directory](#data-directory), so a restart, the hourly update included, does not
report it all again. A waiting time that was running does start over, and so it
does when no check ran for two minutes or the clock was set forward or back:
only time that was watched counts.

Switching alerts on, which saving the first address does, does not report what
already stands one problem at a time. It is recorded as known, and **one
confirmation message** goes to the address and names it. A new address gets that
message too.

A state file that is missing or cannot be used counts as a first start: what is
open at that first look is taken as known and is not sent. What has not been read
yet at that moment is reported when it is. What was recorded as known gets its
recovery like anything that was reported.

### The webhook

The address is a **secret**: it usually carries its token. It is stored in
`settings.json` in the data directory and so is in every backup and copy of that
directory, like the other secrets there. No answer of the API gives it back (the
card shows scheme, host and port), the audit log records the address field as
`<redacted>`, and the state file, the logs, the support bundle and the wall do
not carry it.

- With `https://` the certificate is always verified and that cannot be switched
  off. A service with a self-signed certificate is reached over `http://`, or
  with a certificate authority this machine trusts.
- `http://` is allowed, and the token then travels unencrypted; the card warns
  about it for any machine but this one. Addresses in your own network and on
  this machine are allowed.
- A redirect is not followed: enter the final address.
- The proxy variables of the environment apply. A proxy sees the whole of an
  `http://` request, token included.
- **Send test message** makes one attempt to the stored address, at most every
  10 seconds, also while alerts are off. The card says how it went in a sentence
  of its own; nothing the other end answered is shown. A test that arrives also
  ends the wait after a failure: what was held up is sent right away.

### The document

Each message is a `POST` with a JSON document, version 1; every key is described
in the [API contract](api-contract.md#alerting). `events` holds the facts,
`title`, `message` and `text` say the same as prose for receivers that know
nothing of this document, and `delivery_id` is the same for every retry.
**Delivery is at least once**, so a receiver that must not act twice drops
repetitions by that id.

**What the receiver learns:** the names you gave your clusters and nodes, sensor
names, and for `node-disk` the mountpoint of the filesystem. A volume you named
yourself is part of that path (`/var/mnt/<name>`), **so its name is sent to the
webhook receiver**. A filesystem of the host is named by its role, not by its
path. The document never holds the address, an error text of a node, a network
address, the subject of a certificate or a digest.

Nor does it hold a node's hardware UUID. In `node.id` and `key` a node goes by
an identifier made up for this installation, which stays the same across
restarts and updates and cannot be turned back without the state file. A state
file that is lost or cannot be used gives every node a new one.

Two receivers, **from their own documentation and not tried by this project
against a real service**:

- **ntfy** takes templates in the address, which turn the document into a title
  and a text:
  `https://ntfy.example.com/holzkube?tpl=yes&t={{.title}}&m={{.message}}`
- **Slack** incoming webhooks ask for a `text` key, which the document has: the
  webhook address is entered as it is.

### Delivery

One attempt has 10 seconds. A timeout, no connection, a `408`, `425`, `429` or
`5xx` is tried again after 1, 5 and 30 minutes, four attempts in all; a
`Retry-After` of up to 5 minutes is waited for. Any other `4xx`, a certificate
that is not trusted and a redirect are not retried, because only you can fix
them. After a message was given up, what has still not been told goes into a new
one an hour later, and so on while it stays. The confirmation of a new address is
not repeated.

The card shows the last delivery, and [`/metrics`](#metrics) says whether the
last one failed.

### `--dry-run`

A dry run evaluates and lists, and **sends nothing**: no alert, no confirmation
and no test message. It writes no alert state either; `alerting/state.json` stays
as it was. What would have been sent is listed on the card as not sent. An
address you save is stored all the same, because that is your own act.

### What alerts do not do

- **Nothing leaves while the machine holzkube-manager runs on is off**, or the
  service is not running. There is no heartbeat that would tell the receiver, so
  silence is not proof that all is well.
- **A version rolled back to one without alerts loses the address.** It does not
  know the setting, and the next time it writes `settings.json` the address is no
  longer in it. A wall link in use on a screen is enough to make it write, within
  about a minute. Enter the address again after updating.
- A running job holds back "not reachable" for the nodes of its cluster until it
  ends, however long that takes.
- No quiet hours, no escalation, no second receiver and no rules per node.

## Metrics

```
GET /metrics
```

Prometheus text exposition. **No session** — a scraper has none, and an endpoint
behind the session cookie is one nobody can scrape, whose usual consequence is a
second listener with no authentication at all. What guards it is the host
allowlist that guards everything else here, and a listener that stays on
loopback unless you moved it. On a host name that is SSO-only (the name you
publish behind a reverse proxy) the route answers 404: the export names your
nodes and says when their certificates end, and a scraper reaches the daemon
on its LAN address instead.

```yaml
scrape_configs:
  - job_name: holzkube-manager
    scheme: https
    static_configs:
      - targets: ['127.0.0.1:8443']
```

What it exports is what this instance knows and nothing else has: nodes per
stage, seconds left on each cluster's client certificate, job records by kind
and state, confirmed etcd members, how old each cluster's newest etcd snapshot
is and whether its backup schedule is overdue
(`holzkube_etcd_snapshot_age_seconds`, `holzkube_etcd_snapshot_overdue`),
whether the audit chain verified at startup, the certificate expiry of every
control-plane node (`holzkube_node_certificate_seconds`) and whether a node's
configuration differs from its baseline
(`holzkube_node_config_drift`, `holzkube_cluster_config_drift`,
`holzkube_cluster_config_nodes_judged`,
`holzkube_node_config_read_age_seconds`; see [Configuration
drift](#configuration-drift)). And how the [alert channel](#alerts) stands:
whether it sends (`holzkube_alerting_enabled`), what is open by kind
(`holzkube_alerting_conditions_firing`), how long ago a message was last
delivered (`holzkube_alerting_last_delivery_age_seconds`) and whether the last
one was given up (`holzkube_alerting_delivery_failing`). Their only label is
`kind`.

**Export, never ingest.** This endpoint does not become a monitoring pipeline:
it sends nothing by itself, keeps no history and holds no time series. What
holzkube-manager sends on its own is described under [Alerts](#alerts).

Two properties are deliberate and worth knowing before writing a rule against
it. **The counts per stage never carry a node as a label value**, so those
series follow the number of clusters rather than the size of the fleet — what an
operator graphs is "how many nodes are down", and the dashboard answers "which
one". The per-node series (`holzkube_node_certificate_seconds`,
`holzkube_node_config_drift` and `holzkube_node_config_read_age_seconds`) are the
exception: they carry the host name, never the machine id, so they grow with the
size of the fleet. And
`holzkube_cluster_client_certificate_seconds` **goes negative**: an expired
certificate is a named state rather than a missing metric, because the failure
it describes takes every node in the cluster down in the same second and a
series that vanished at expiry would go blank exactly when somebody needed it.

## Development

```sh
task ci                # the gates CI runs, in CI's order
task test              # go test ./... -race
task test:web          # vitest, both projects
task test:web:browser  # only the tests that measure layout in a real browser
task lint              # golangci-lint and Biome
task fmt               # gofmt and Biome, in place
task dev               # Vite dev server, proxying /api to :8443
task clean             # build output, never the tracked dist placeholder
task release:snapshot  # cross-compiled archives locally, without publishing
```

### The frontend tests need a browser

`task test:web` runs two vitest projects. Most tests run under jsdom, which is
fast and lays nothing out. A small second project opens the UI in a headless
Chromium, because two of the things this app has to get right — that an installer
repository name never wraps into a different image's name, and that the schematic
detail dialog is not clamped narrow — are facts about layout, and no assertion
available in jsdom can distinguish them.

Install the browser once:

```sh
npm --prefix web exec -- playwright install chromium
```

Roughly 150MB, cached afterwards. Run through the project's own playwright so the
browser matches the pinned version. If it is missing, the test run says so and
repeats this command. CI installs it the same way, so the gate is not one that
only exists there.

Run `./bin/holzkube-managerd` in one terminal and `task dev` in another; the dev server
proxies `/api` to `https://127.0.0.1:8443` and accepts the self-signed
certificate.

### Module layout

`cmd/holzkube-managerd` depends on the light `pkg/machinery` only. The Talos
**root** module (where the Docker and QEMU provisioners live) pulls in a large
part of an operating system, so it stays out of this module entirely: bring a
throwaway cluster up with `talosctl cluster create` instead.
`internal/depguard_test.go` fails the build if a root-module package ever
reaches the product's module graph.

### Running the same gates CI runs

`task ci` exists because it did not, and the gap had a cost: local runs used
`task test` and `task lint:web`, CI additionally ran a pinned Go linter and the
frontend suite, and `main` sat red for nine commits while every local run was
green. A local binary built against an older Go than `go.mod` targets refuses to
run at all, which is why `task lint:go` prints the version it is using next to
the one CI pins.

When the local binary refuses, `task lint:go:install` fetches the pinned version
into `./bin` — the same tarball, at the same version, that the CI action
downloads. It is three lines and it ends a sentence this project has said too
often: "the linter does not run here", which costs a round trip through CI for
every finding and turns a misnamed doc comment into an eight-minute wait.

**A green local run is not a green CI run** unless it ran the same things.

## Documentation

- [`api-contract.md`](api-contract.md) — error taxonomy, routes, CSRF
  rules and the audit query contract.

## Licence

holzkube-manager is free software under the **GNU Affero General Public License,
version 3** — see [`LICENSE`](../LICENSE).

The Affero clause is the reason for this choice rather than a plain GPL: section
13 covers the case that matters for a management UI, namely a modified holzkube-manager
offered to other people over a network. If you run a changed version and let
anyone else use it, they are entitled to your changes. Running an unmodified
holzkube-manager on your own cluster obliges you to nothing.

### Third-party notices

The binaries contain other people's free software: about a hundred Go modules,
the Go standard library and runtime, and the npm packages, styles and fonts of
the web interface. Their licences — MIT, BSD, ISC, Apache-2.0, MPL-2.0, 0BSD and,
for the fonts, OFL-1.1 — all allow this, and most ask one thing in return: that
their copyright notice and licence text travel with every copy. They do, in
`THIRD_PARTY_NOTICES.txt`, which is in both release archives and which the
daemon serves at `/THIRD_PARTY_NOTICES.txt` (the "Licences" link beside
"Source").

The file is generated at build time by `internal/thirdparty/cmd/notices`, from
what is actually in the binary: the modules `go list -deps` reports for the
release build, and the npm packages the bundler put into the bundle — a
dependency nothing imports is not listed, because it ships nothing. Each licence
is read from its text, never from package metadata, and the build **fails** on a
component whose licence file is missing, unrecognised, or one this project may
not ship (GPL family, SSPL, BUSL, Commons Clause, non-commercial terms), and on
MPL-2.0 code marked "Incompatible With Secondary Licenses". `go test
./internal/thirdparty` holds the same check against the Go dependency graph, so
a new module under such a licence fails the gate before anything is built from
it.

A package that ships no licence file at all cannot pass. Where its upstream
repository has one, the text goes into `internal/thirdparty/overrides/`, with
the source and commit it was read from, and the generator refuses the override
the moment the package starts shipping a file of its own.

## Contributing

See [`CONTRIBUTING.md`](../CONTRIBUTING.md) for the toolchain and the checks a
change has to pass, and [`SECURITY.md`](../SECURITY.md) before reporting anything
that looks like a vulnerability — please do not open a public issue for those.
