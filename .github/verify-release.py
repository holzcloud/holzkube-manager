#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 holzcloud.ch
# SPDX-License-Identifier: AGPL-3.0-only
"""Hold a published release against what an operator actually downloads.

goreleaser reporting success means it uploaded what it built. It does not mean
the release carries what deploy/holzkube-manager-update.sh needs, and the two
came apart once already: the script picked the first asset whose name ended in
`linux_<arch>.tar.gz`, and the release began carrying two of those the moment
holzkubectl got an archive of its own.

So this asks the API for the release that now exists and checks the things
the update path depends on. Every one of them can be false while goreleaser is
green, which is the only reason to check them at all:

  - every required linux architecture is there (linux/arm64 alone for now); a
    release missing one installs on part of the fleet and says nothing about
    the rest.
  - exactly one daemon archive per architecture, because the script's selector
    would otherwise be choosing between two and could not say why.
  - checksums.txt, without which the script refuses to install anything.
  - an SBOM beside every archive (<archive>.sbom.json), because the release
    page promises one and nothing else would notice it missing.
  - provenance.intoto.jsonl, the Sigstore bundle of the build attestation, so a
    downloaded release can be verified without asking GitHub.
  - not a draft, because the update script skips drafts and a release nothing
    can see is not a release; and a prerelease, because every release of this
    alpha is one.
  - the notes are the changelog entry and not goreleaser's commit list.

And then it downloads what an operator downloads -- the daemon archive and
checksums.txt, from GitHub rather than from dist/ -- and checks two things
about the bytes themselves:

  - checksums.txt names the archive with the sha256 it actually has, which is
    the comparison the update script makes before it installs.
  - `gh attestation verify` accepts the archive and checksums.txt: a build
    provenance attestation exists for exactly these bytes, signed for this
    repository by this workflow on a GitHub-hosted runner. That is the check
    docs/guide.md tells operators to run, run here first.

Both kinds of release carry checksums.txt.sig, a signature over checksums.txt
made with the release key whose public half is embedded in the update script
(RELEASE_SIGNER_KEY). That signature, not GitHub, is what the update script
trusts, so it is checked here against the very key the script carries.

A release built on the operator's own machine (--local) has no CI run behind it
and therefore no build provenance: the signature is then the only anchor, and
the provenance checks are skipped. Without --local both are required.

Usage: verify-release.py [--local] <repo> <tag>   (GITHUB_TOKEN in the environment)
"""

import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import urllib.error
import urllib.request

# The architectures a release must carry. Named here rather than derived from
# the response, because deriving them from what arrived would make this agree
# with whatever it is handed.
# linux/arm64 alone since 2026-10-02: the operator's releases are for the
# Raspberry Pi 5 only (.goreleaser.yaml).
REQUIRED_LINUX_ARCHES = ("arm64",)

DAEMON_PREFIX = "holzkube-manager_"

# goreleaser's `sboms:` names each document after its archive (.goreleaser.yaml).
SBOM_SUFFIX = ".sbom.json"

# The workflow whose release job signs the attestation. An attestation signed by
# any other workflow of the repository is not one this release produced.
SIGNER_WORKFLOW = ".github/workflows/ci.yml"

SIGNATURE_NAMESPACE = "holzkube-manager-release"
UPDATE_SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "deploy", "holzkube-manager-update.sh")


def release_signer_key() -> str:
    """The public key the update script trusts, read from the script itself so
    this check and the host can never disagree about who signs."""
    with open(UPDATE_SCRIPT) as f:
        m = re.search(r"^RELEASE_SIGNER_KEY='(ssh-ed25519 [A-Za-z0-9+/=]+)'", f.read(), re.M)
    if not m:
        sys.exit("::error::RELEASE_SIGNER_KEY not found in deploy/holzkube-manager-update.sh")
    return m.group(1)


def check_signature(sums_path: str, sig_path: str) -> list:
    """ssh-keygen -Y verify, the same command the update script runs."""
    with tempfile.TemporaryDirectory() as tmp:
        signers = os.path.join(tmp, "allowed_signers")
        with open(signers, "w") as f:
            f.write(f"{SIGNATURE_NAMESPACE} {release_signer_key()}\n")
        with open(sums_path, "rb") as sums:
            result = subprocess.run(
                ["ssh-keygen", "-Y", "verify", "-f", signers, "-I", SIGNATURE_NAMESPACE,
                 "-n", SIGNATURE_NAMESPACE, "-s", sig_path],
                stdin=sums, capture_output=True, text=True,
            )
    if result.returncode != 0:
        return ["checksums.txt.sig is not a valid signature of checksums.txt by the release "
                "key; the update script would refuse this release"]
    return []


def fetch(repo: str, tag: str) -> dict:
    url = f"https://api.github.com/repos/{repo}/releases/tags/{tag}"
    req = urllib.request.Request(
        url,
        headers={
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
            "Authorization": f"Bearer {os.environ['GITHUB_TOKEN']}",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=30) as resp:
            return json.load(resp)
    except urllib.error.HTTPError as err:
        # A 404 here is the draft case and worth naming as such: the tag exists,
        # the archives exist, and this endpoint cannot see the release because
        # /releases/tags does not serve drafts -- which is exactly what the
        # update script would experience.
        if err.code == 404:
            sys.exit(
                f"::error::no published release for {tag}. Either it is still a draft, "
                f"in which case the update script cannot see it either, or the tag and the "
                f"release have come apart."
            )
        raise


def download(repo: str, tag: str, name: str, into: str) -> str:
    """Fetches one asset the way an operator would get it: from the release
    GitHub serves, through gh, which handles the redirect to the storage host
    and the token."""
    subprocess.run(
        ["gh", "release", "download", tag, "--repo", repo, "--pattern", name, "--dir", into],
        check=True,
    )
    return os.path.join(into, name)


def check_bytes(repo: str, tag: str, archive: str, local: bool = False) -> list:
    """Downloads the daemon archive and checksums.txt and checks the bytes: the
    checksum the update script compares, and the provenance attestation."""
    problems = []
    with tempfile.TemporaryDirectory() as tmp:
        try:
            archive_path = download(repo, tag, archive, tmp)
            sums_path = download(repo, tag, "checksums.txt", tmp)
            sig_path = download(repo, tag, "checksums.txt.sig", tmp)
        except (subprocess.CalledProcessError, OSError) as err:
            return [f"could not download {archive} and checksums.txt from {tag}: {err}"]

        with open(archive_path, "rb") as f:
            actual = hashlib.sha256(f.read()).hexdigest()
        listed = None
        with open(sums_path) as f:
            for line in f:
                fields = line.split()
                if len(fields) == 2 and fields[1].lstrip("*") == archive:
                    listed = fields[0]
        if listed is None:
            problems.append(
                f"checksums.txt does not name {archive}; the update script would refuse it"
            )
        elif listed != actual:
            problems.append(
                f"checksums.txt gives {archive} as {listed}, the served bytes are {actual}; "
                f"the update script would refuse it"
            )

        problems.extend(check_signature(sums_path, sig_path))
        if local:
            return problems

        # gh reads GITHUB_TOKEN from the environment. --signer-workflow and
        # --deny-self-hosted-runners narrow "some workflow of this repository"
        # to the release job this repository actually runs.
        for path in (archive_path, sums_path):
            result = subprocess.run(
                [
                    "gh", "attestation", "verify", path,
                    "--repo", repo,
                    "--signer-workflow", f"{repo}/{SIGNER_WORKFLOW}",
                    "--deny-self-hosted-runners",
                ],
                capture_output=True,
                text=True,
            )
            if result.returncode != 0:
                detail = (result.stderr or result.stdout).strip().splitlines()
                problems.append(
                    f"gh attestation verify refuses {os.path.basename(path)}: "
                    f"{detail[-1] if detail else 'exit ' + str(result.returncode)}; "
                    f"an operator following the guide would be told the same"
                )
    return problems


def main() -> int:
    args = [a for a in sys.argv[1:] if a != "--local"]
    local = len(args) != len(sys.argv) - 1
    repo, tag = args[0], args[1]
    release = fetch(repo, tag)
    names = [a["name"] for a in release.get("assets", [])]

    problems = []

    if release.get("draft"):
        problems.append("the release is a draft; the update script skips drafts")
    # Every release is a prerelease since 2026-09-26 (alpha); the update script
    # reads the release list rather than /releases/latest because of it.
    if not release.get("prerelease"):
        problems.append(
            "the release is not marked prerelease; every release of this alpha is one "
            "(.goreleaser.yaml release.prerelease)"
        )

    for arch in REQUIRED_LINUX_ARCHES:
        suffix = f"_linux_{arch}.tar.gz"
        hits = [n for n in names if n.startswith(DAEMON_PREFIX) and n.endswith(suffix)]
        if not hits:
            problems.append(f"no {DAEMON_PREFIX}*{suffix}: nothing to install on linux/{arch}")
        elif len(hits) > 1:
            problems.append(
                f"{len(hits)} daemon archives for linux/{arch} ({', '.join(hits)}); "
                f"the update script's selector would be picking one of them blind"
            )

    if "checksums.txt" not in names:
        problems.append(
            "no checksums.txt; the update script refuses to install from this release"
        )

    # One SBOM per archive, daemon and holzkubectl alike.
    for name in names:
        if name.endswith(".tar.gz") and f"{name}{SBOM_SUFFIX}" not in names:
            problems.append(f"no {name}{SBOM_SUFFIX}: the archive has no SBOM beside it")
    if "checksums.txt.sig" not in names:
        problems.append(
            "no checksums.txt.sig; the update script refuses to install from this release"
        )
    if not local and "provenance.intoto.jsonl" not in names:
        problems.append(
            "no provenance.intoto.jsonl: the release carries no signed provenance "
            "file beside the archives (ci.yml, 'Put the provenance bundle on the release')"
        )
    if not any(n.endswith(SBOM_SUFFIX) for n in names):
        problems.append(f"no *{SBOM_SUFFIX} at all: the release carries no SBOM")

    # The version in the asset names is the tag without its v, and a mismatch
    # means goreleaser released something other than what was asked for.
    version = re.sub(r"^v", "", tag)
    mismatched = [
        n for n in names if n.startswith(DAEMON_PREFIX) and f"_{version}_" not in n
    ]
    if mismatched:
        problems.append(
            f"daemon archives that do not carry version {version}: {', '.join(mismatched)}"
        )

    # The notes are the changelog entry (release-notes.py). A page without its
    # heading means goreleaser was not handed them and fell back to the commit
    # list -- the release exists and says nothing an operator can read.
    if f"## What's new in {tag}" not in (release.get("body") or ""):
        problems.append(
            f"the release notes do not carry the changelog entry for {tag}; "
            f"the page shows something other than .github/release-notes.py's output"
        )

    print(f"release {tag}: {len(names)} assets")
    for name in sorted(names):
        print(f"  {name}")

    # The bytes are only worth checking once the release has the shape above;
    # a missing archive or checksums.txt is already reported.
    if not problems:
        for arch in REQUIRED_LINUX_ARCHES:
            archive = f"{DAEMON_PREFIX}{version}_linux_{arch}.tar.gz"
            problems.extend(check_bytes(repo, tag, archive, local))

    if problems:
        for problem in problems:
            print(f"::error::{problem}")
        return 1

    print(f"::notice::{tag} carries linux/{' and linux/'.join(REQUIRED_LINUX_ARCHES)}, "
          f"checksums, a valid signature, SBOMs and its changelog, is a published "
          f"prerelease, and its archive matches checksums.txt"
          + ("" if local else " and carries a verified build provenance"))
    return 0


if __name__ == "__main__":
    sys.exit(main())
