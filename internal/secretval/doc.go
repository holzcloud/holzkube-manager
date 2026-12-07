// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

// Package secretval holds the one type for a value that must not be printed: a
// webhook address with a token in it, such as the one an operator might give
// for https://ntfy.example.com/holzkube.
//
// Redacting at every place that formats an error or writes a log line is a rule
// somebody forgets at the next call. A [Secret] cannot be printed: fmt with any
// verb, slog, JSON and text marshalling all write [Redacted], or nothing when
// it is not set.
//
// The value sits behind a pointer for one reason. fmt cannot call a method on
// an unexported field of a struct and prints what it finds there by reflection,
// so a Secret that held a string would be printed in full by %+v on whatever
// carries it; behind a pointer, all that can be printed is a memory address.
//
// # Convention
//
//  1. At rest, a secret is a plain string in a record of the store, a file of
//     mode 0600 in a directory of mode 0700. The record type never prints that
//     field itself: it has Format, String, GoString and LogValue methods that
//     put [Redacted] in its place.
//  2. The type enters and leaves the record in exactly one place: [New] when the
//     record is loaded, [Secret.Reveal] when it is written.
//  3. Everything above that carries a Secret: services, clients, senders. Reveal
//     is called only by code that really puts the value on the wire or into the
//     file.
//  4. A view, meaning a response of the API, never carries a Secret and never a
//     string taken from one. It says whether the value is set and, where that
//     is no secret, shows a part such as the host. A request may carry a
//     *Secret to receive one: an omitted field (nil) means keep, an empty
//     string means remove. The placeholder sent back is refused with
//     [ErrRedacted], so a view returned unchanged cannot overwrite what is
//     stored.
//  5. The audit log's allowlist never names the field, so its default writes
//     the marker.
//
// # What the type does not protect
//
// A string that somebody took from Reveal and copied into a variable, an error
// text or a log line is an ordinary string. That includes errors from other
// packages: net/url and net/http quote the whole address they were given. So
// the callers of Reveal are few, and each is listed with its reason in
// reveal_guard_test.go; a call from a file that is not on that list fails the
// tests, and so does an entry whose file no longer calls it.
package secretval
