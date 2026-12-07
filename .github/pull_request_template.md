<!--
SPDX-FileCopyrightText: 2026 holzcloud.ch
SPDX-License-Identifier: AGPL-3.0-only
-->
## What this changes

<!-- One or two sentences. The diff shows how; say what and why. -->

## What this serves

<!-- The issue this fixes, or the behaviour a user gains. If the change builds
     an area the sidebar still marks as coming, say so. -->

## Origin

- [ ] Written for this project, or listed under "Code taken from others" in `NOTICE` with its licence checked from the real text
- [ ] Ideas modelled on another project are named under "Ideas from" in `NOTICE`

## Gates

Run against this change, not against an earlier build:

- [ ] `task build`
- [ ] `golangci-lint run` — no issues
- [ ] `go test ./...` (`task test` runs the same suite with `-race`)
- [ ] `npm --prefix web test`
- [ ] `npm --prefix web run lint`

All five run for a change on either side. The binary embeds the UI bundle, so a
frontend change that fails to build is a Go build failure, and a Go change can
break the API contract the frontend tests assert against.
CI runs them again on this pull request (**Build, lint and test**), plus the Go
suite under `-race`, `govulncheck` and the layout check; `task ci` runs
the same chain locally.

- [ ] Documentation updated, or nothing user-visible changed
- [ ] No credentials, kubeconfigs, talosconfigs or private keys in the diff,
      including in test fixtures
