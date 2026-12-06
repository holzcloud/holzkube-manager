// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package support

// ConfigForBundle is configForBundle, for the test of what leaves the
// installation when a node's configuration does not parse. The simulator
// cannot serve such a configuration -- it parses its own with the same
// machinery -- so the decision is tested where it is made.
var ConfigForBundle = configForBundle
