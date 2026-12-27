#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 holzcloud.ch
# SPDX-License-Identifier: AGPL-3.0-only
#
# Cuts a release on the maintainer's own machine, for when GitHub Actions
# cannot do it (no minutes left). The pipeline stays the preferred way; this
# is the same steps by hand, plus the one the pipeline cannot do: it signs
# checksums.txt with the release key, which is what deploy/holzkube-manager-update.sh
# trusts.
#
#   tools/release-local.sh v0.12.2 "annotation text"
#
# Runs `task ci:fast` first (race detector on, all gates in parallel).
#
# Needs: a clean checkout of main that equals origin/main, `gh` logged in,
# goreleaser and syft on PATH (versions as in .github/workflows/ci.yml), Node
# for the web build, and the private release key. A release built here carries
# no build provenance (there is no CI run to attest); the signature is its
# anchor, and verify-release.py is run with --local at the end.
#
# HKM_RELEASE_KEY  private key, default ~/.config/holzkube-manager-release/release-signing
# HKM_REPO         owner/name, default read from the origin remote
# HKM_RELEASE_LOGS where each run's output is kept, default
#                  ~/.cache/holzkube-manager/release-logs (outside the checkout,
#                  so a failed run leaves the tree clean for the next one)
set -euo pipefail

TAG=${1:?usage: $0 vX.Y.Z "annotation"}
NOTES=${2:-$TAG}
KEY=${HKM_RELEASE_KEY:-$HOME/.config/holzkube-manager-release/release-signing}
cd "$(git rev-parse --show-toplevel)"

case "$TAG" in v[0-9]*) ;; *) echo "a release tag starts with v and a digit: $TAG" >&2; exit 1 ;; esac
[[ -f $KEY ]] || { echo "release key not found: $KEY" >&2; exit 1; }
for tool in gh goreleaser syft ssh-keygen python3 npm; do
  command -v "$tool" >/dev/null || { echo "$tool is not on PATH" >&2; exit 1; }
done

# The key on disk must be the one the update script trusts, or the host would
# refuse the release this run produces.
want=$(sed -n "s/^RELEASE_SIGNER_KEY='\(ssh-ed25519 [A-Za-z0-9+\/=]*\)'.*/\1/p" deploy/holzkube-manager-update.sh)
have=$(ssh-keygen -y -f "$KEY" | awk '{print $1" "$2}')
[[ -n $want && $want == "$have" ]] || { echo "the release key does not match RELEASE_SIGNER_KEY in the update script" >&2; exit 1; }

[[ $(git rev-parse --abbrev-ref HEAD) == main ]] || { echo "not on main" >&2; exit 1; }
[[ -z $(git status --porcelain) ]] || { echo "working tree not clean" >&2; exit 1; }
git fetch -q origin main
[[ $(git rev-parse HEAD) == "$(git rev-parse origin/main)" ]] || { echo "main differs from origin/main" >&2; exit 1; }
if git rev-parse -q --verify "refs/tags/$TAG" >/dev/null || git ls-remote --exit-code --tags origin "refs/tags/$TAG" >/dev/null 2>&1; then
  echo "$TAG already exists; a release tag is never moved" >&2; exit 1
fi

python3 - "$TAG" <<'PY'
import json, sys
tag = sys.argv[1]
releases = json.load(open('internal/changelog/changelog.json'))
if releases[0]['version'] != tag:
    sys.exit(f"internal/changelog/changelog.json must start with {tag}; it starts with {releases[0]['version']}")
PY

# Everything from here on is also written to a log: the gates run side by side,
# and a failing one's lines are gone from the terminal by the time the others
# finish.
LOG_DIR=${HKM_RELEASE_LOGS:-$HOME/.cache/holzkube-manager/release-logs}
mkdir -p "$LOG_DIR"
LOG=$LOG_DIR/$TAG-$(date +%Y%m%dT%H%M%S).log
exec > >(tee -i "$LOG") 2>&1
echo "output is also written to $LOG"
on_exit() {
  local rc=$1
  [[ $rc -eq 0 ]] || echo "release failed (exit $rc); full output: $LOG" >&2
  exit "$rc"
}
trap 'on_exit $?' EXIT

# Every gate, at once and with the race detector, on the commit being
# released: the full gate belongs to a release, and here it costs no Actions
# minutes. Before the tag exists, so a red gate leaves nothing to clean up.
if command -v task >/dev/null; then TASK=task; else TASK=./bin/task; fi
# prefixed: each line names the task it came from.
"$TASK" --output=prefixed ci:fast

REPO=${HKM_REPO:-$(git remote get-url origin | sed -E 's#(git@github.com:|https://github.com/)##; s#\.git$##')}

printf '%s\n' "$NOTES" > /tmp/hkm-tag-message
git tag -a "$TAG" -F /tmp/hkm-tag-message
cleanup_tag() { git tag -d "$TAG" >/dev/null 2>&1 || true; }
trap 'rc=$?; [[ $rc -eq 0 ]] || cleanup_tag; on_exit $rc' EXIT

git tag -l --format='%(contents)' "$TAG" > /tmp/hkm-tag-annotation
python3 .github/release-notes.py "$TAG" /tmp/hkm-tag-annotation > /tmp/hkm-release-notes.md

# Build only; publishing is done below with gh, after signing.
goreleaser release --clean --skip=publish --release-notes=/tmp/hkm-release-notes.md

ssh-keygen -Y sign -q -f "$KEY" -n holzkube-manager-release dist/checksums.txt

# Check what will be uploaded before it is public.
signers=$(mktemp); printf 'holzkube-manager-release %s\n' "$want" > "$signers"
ssh-keygen -Y verify -f "$signers" -I holzkube-manager-release -n holzkube-manager-release \
  -s dist/checksums.txt.sig < dist/checksums.txt >/dev/null
rm -f "$signers"

git push origin "refs/tags/$TAG"
trap 'on_exit $?' EXIT
gh release create "$TAG" --repo "$REPO" --verify-tag --prerelease \
  --title "$TAG" --notes-file /tmp/hkm-release-notes.md \
  dist/*.tar.gz dist/*.sbom.json dist/checksums.txt dist/checksums.txt.sig

GITHUB_TOKEN=$(gh auth token) python3 .github/verify-release.py --local "$REPO" "$TAG"
echo "released $TAG: https://github.com/$REPO/releases/tag/$TAG"
