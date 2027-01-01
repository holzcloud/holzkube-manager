<!--
SPDX-FileCopyrightText: 2026 holzcloud.ch
SPDX-License-Identifier: AGPL-3.0-only
-->
<p align="center">
  <img src="docs/brand/banner.png" alt="holzkube-manager — self-hosted management for Talos Linux and Kubernetes">
</p>

<p align="center">
  <img src="https://img.shields.io/badge/status-alpha-ec8272?style=flat-square&labelColor=150e08" alt="Status: alpha">
  <a href="https://github.com/holzcloud/holzkube-manager/releases"><img src="https://img.shields.io/github/v/release/holzcloud/holzkube-manager?include_prereleases&style=flat-square&color=ef7a4d&labelColor=150e08" alt="Latest release"></a>
  <a href="https://github.com/holzcloud/holzkube-manager/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/holzcloud/holzkube-manager/ci.yml?branch=main&style=flat-square&labelColor=150e08&label=CI" alt="CI"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/holzcloud/holzkube-manager"><img src="https://api.scorecard.dev/projects/github.com/holzcloud/holzkube-manager/badge" alt="OpenSSF Scorecard"></a>
  <img src="https://img.shields.io/badge/Talos-v1.12%20–%20v1.15-ef7a4d?style=flat-square&labelColor=150e08" alt="Talos v1.12 to v1.15">
  <img src="https://img.shields.io/badge/Raspberry%20Pi%205-linux%2Farm64-ef7a4d?style=flat-square&labelColor=150e08" alt="Raspberry Pi 5, linux/arm64">
  <a href="LICENSE"><img src="https://img.shields.io/github/license/holzcloud/holzkube-manager?style=flat-square&color=ef7a4d&labelColor=150e08" alt="AGPL-3.0"></a>
  <a href="https://github.com/sponsors/holzcloud"><img src="https://img.shields.io/badge/sponsor-%E2%99%A5-ef7a4d?style=flat-square&labelColor=150e08&logo=githubsponsors&logoColor=ea4aaa" alt="Sponsor"></a>
</p>

<p align="center">
  <b><a href="https://holzcloud.ch/holzkube-manager">Project page</a></b> ·
  <a href="docs/guide.md">Guide</a> ·
  <a href="https://github.com/holzcloud/holzkube-manager/releases">Releases</a>
</p>

**holzkube-manager** is a self-hosted web interface for
[Talos Linux](https://www.talos.dev) and the Kubernetes clusters on top of it,
and a lightweight alternative to Sidero Omni for a homelab or a small site. It
is a single Go binary with the interface compiled in. It runs beside the
cluster, not in it, so a Raspberry Pi on the same network is enough. It talks to
the Talos machine API and the Kubernetes API directly and shows what the cluster
just said, nothing cached or guessed.

> [!WARNING]
> **Alpha software under heavy development.** Any release can change or remove
> features, the API and the data directory format, and an update can break
> things. Back up the data directory (see the
> [guide](docs/guide.md#backups)) and read the release notes before updating.

![The holzkube-manager dashboard: clusters, nodes, and the state of the instance](docs/screenshots/dashboard.png)

## What it does

- **Cluster management:** adopt an existing Talos cluster from its talosconfig
  or provision a new one, and follow nodes as they join or leave.
- **Live node hardware:** load per core, temperatures, fans, memory, disks and
  network, with 24 hours of history kept across restarts.
- **Kubernetes:** workloads, pods and why one is broken, events, storage,
  networking, cordon and drain, apply a manifest, run a command in a container;
  removing a node cordons and drains it first and honours every
  PodDisruptionBudget, and deletes its Kubernetes node object at the end.
- **Upgrades:** Talos upgrades built from Image Factory schematics, one node at
  a time behind an etcd health gate (workers get a Kubernetes gate too: every
  other node Ready, no PodDisruptionBudget that would hold a pod). Each node is
  cordoned and drained before its restart and uncordoned once it is Ready
  again. Never without a fresh etcd snapshot. Kubernetes upgrades follow the order of
  `talosctl upgrade-k8s`.
- **etcd backup and restore:** snapshots on a schedule (every 6 hours, daily or
  weekly), with download, checksum and an "overdue" warning. An automated
  restore reads the uploaded snapshot through, keeps a copy of the current etcd
  where it still answers, wipes etcd on every control-plane node (their
  `EPHEMERAL` data is lost) and recovers the cluster from it.
- **Certificates and security:** certificate expiry read from the cluster and
  warned about, SecureBoot and disk encryption, local account plus OIDC single
  sign-on, roles, re-authentication before destructive actions and before
  downloading credentials or backups, a hash-chained audit log, and a
  `--dry-run` mode that refuses every change.
- **Configuration drift:** the active configuration of every node is read every
  few hours and compared with what holzkube-manager last knew or set itself. A
  change made at the node (talosctl, another operator) shows up with its diff on
  the node page, as a row on the cluster card and in `/metrics`, and as a banner
  once it has stayed unconfirmed for a day; "this is intended" makes the new
  state the baseline and changes nothing on the node.
- **Alerts:** a message to one webhook when something needs attention: a node
  that stays unreachable, a disk or a temperature over its line, overdue etcd
  snapshots, a certificate close to expiry, configuration drift that has stood
  for a day. One message per change rather than per check, and one when it is
  fine again. Set up in Settings, where the address is treated as a secret.
  Nothing is sent while the machine it runs on is off
  ([guide](docs/guide.md#alerts)).
- **Configuration changes:** a patch is planned against what the node has right
  now, and the apply is refused, with a sentence saying what changed, if somebody
  changed the node in between (talosctl, another operator). Two applies to one
  node run one after the other.
- **Power:** stop, start or restart a cluster, a node or an app; Wake-on-LAN
  brings a node back.
- **The host itself:** a Host page for the machine it runs on, with live CPU,
  memory, disks and temperatures, charts over 1, 6 and 24 hours, a warning that
  names its reason, restart, shut down and a check for updates, and a
  self-update that rolls back if the service does not answer afterwards.
- **What's new:** after every update the first start opens a screen with the
  notes of the new version, one tab per release; Settings, About opens it again.
- **Around it:** a wall view for an office screen (one link per cluster), a phone-friendly interface,
  Prometheus `/metrics`, a support bundle and the `holzkubectl` command line.
- **Verifiable releases:** every archive comes with an SBOM and a signed
  checksum list, and the update refuses a release whose signature does not
  match the key built into it; releases from the workflow also carry a signed
  build provenance ([guide](docs/guide.md#checking-a-download)).

## A look around

![The wall: every node and workload as a tile, never scrolls, always shows how old its data is](docs/screenshots/wall.png)

![The clusters page with nodes, their condition and certificates](docs/screenshots/clusters.png)

![The host page: the machine holzkube-manager runs on, with live values, history and actions](docs/screenshots/host.png)

![The dashboard on a desk and on a phone](docs/screenshots/showcase.png)

## Install

Download the `linux_arm64` archive from the
[newest release](https://github.com/holzcloud/holzkube-manager/releases)
(builds are for the Raspberry Pi 5 only for now), then:

```sh
tar xzf holzkube-manager_*_linux_arm64.tar.gz
./holzkube-managerd
```

Open `https://<host>:8443` and create the first account in the browser. The
certificate is self-signed; compare the fingerprint in your browser with the
`sha256_fingerprint` line in the log before accepting it. To run it as a service
with hourly updates, a container, or from source (Go 1.27 and Node, `task
build`), follow the [guide](docs/guide.md).

## Documentation

- [Guide](docs/guide.md): building, running, configuring and operating
- [API contract](docs/api-contract.md): routes, errors, CSRF and the audit query
- [talossim](docs/talossim.md): the in-process Talos node the tests run against
- [Contributing](CONTRIBUTING.md) and [security](SECURITY.md)

## Licence

Free software under the [GNU Affero General Public License v3](LICENSE) (AGPL-3.0).
Running it on your own cluster obliges you to nothing; if you offer a modified
version to other people over a network, they are entitled to your changes. The
name and the mark are not under the AGPL, see [TRADEMARKS.md](TRADEMARKS.md).

Everything it is built from is free software too. The notices of every
third-party component the binaries contain travel with them: as
`THIRD_PARTY_NOTICES.txt` in each release archive, and behind the "Licences"
link at the foot of every screen. The build refuses a dependency whose licence
it cannot read or may not ship.
