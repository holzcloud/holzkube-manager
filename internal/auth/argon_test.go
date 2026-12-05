// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alexedwards/argon2id"
)

// weakParams are deliberately far below anything holzkube-manager would ship. They
// stand in for "a hash written by an older, cheaper release" and they keep the
// tests that are not about cost from paying a quarter second per verification.
var weakParams = &argon2id.Params{
	Memory:      8 * 1024,
	Iterations:  1,
	Parallelism: 1,
	SaltLength:  16,
	KeyLength:   32,
}

// useTestParams swaps the process-wide active parameters for cheap ones and
// restores whatever was there before.
//
// It lives in a test file on purpose. Production code has no way to lower the
// cost of a hash: the only writers of the active parameters are the
// calibration, which cannot return anything below DefaultParams, and
// UseParamsForTest (testhooks.go), which other packages' tests need because
// they cannot reach this file. That one panics unless testing.Testing() says
// the process is a test binary, so a running daemon cannot take that path
// either -- the operator's decision of 2026-11-26, to keep internal/httpapi's
// suite clear of its timeout under load.
func useTestParams(t *testing.T) {
	t.Helper()
	prev := activeParams.Load()
	activeParams.Store(weakParams)
	t.Cleanup(func() { activeParams.Store(prev) })
}

// TestArgonHashCarriesItsParameters is "parameters stored with the hash" in one
// assertion: the encoded hash is self-describing, so a later verification needs
// no external record of what produced it.
func TestArgonHashCarriesItsParameters(t *testing.T) {
	useTestParams(t)

	h, err := Hash("correct-horse-battery-staple")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}

	if !strings.HasPrefix(h, "$argon2id$") {
		t.Fatalf("hash does not identify its algorithm: %q", h)
	}

	got, _, _, err := argon2id.DecodeHash(h)
	if err != nil {
		t.Fatalf("DecodeHash: %v", err)
	}
	want := ActiveParams()
	if got.Memory != want.Memory || got.Iterations != want.Iterations ||
		got.Parallelism != want.Parallelism || got.KeyLength != want.KeyLength {
		t.Fatalf("encoded parameters = m=%d t=%d p=%d k=%d, want m=%d t=%d p=%d k=%d",
			got.Memory, got.Iterations, got.Parallelism, got.KeyLength,
			want.Memory, want.Iterations, want.Parallelism, want.KeyLength)
	}
}

// TestArgonVerifyCostsAtLeastTheTarget measures the thing that actually
// matters: the cost of a verification. A claimed cost is not a cost.
//
// It makes two assertions, and the split is what took this test from
// permanently red on a loaded host to saying something true everywhere.
//
// The first is absolute and is about the code: the cost calibration *measured*
// for the parameters it chose must reach the target. That number comes from
// argon2id doing the real work, timed by the code under test, at the moment it
// decided -- so it is a measurement and not a claim, which is the whole point
// of the requirement.
//
// The second is relative and is about Verify: verification has to cost roughly
// what calibration measured, because it is meant to be the same work.
//
// What is deliberately *not* asserted is that a verification performed later,
// on a wall clock, exceeds the target. That comparison spans a change in how
// busy the machine is, and it fails in a way that says nothing about the code:
// calibration run while the suite saturates every core picks a cheaper
// parameter set, and the verification that follows it may land in a quiet
// moment and come in under the target. The test then reports a security
// property as broken when what changed was the load. (The underlying effect is
// real and belongs to the product rather than to the test: an instance that
// calibrates on a busy host is permanently cheaper than one that does not.
// measureHash already takes the fastest of several samples for exactly that
// reason, which is as far as this can be pushed without asking the operator to
// pick the moment their service starts.)
func TestArgonVerifyCostsAtLeastTheTarget(t *testing.T) {
	p, measured := CalibrateParams(CalibrationTarget)
	t.Logf("calibrated to m=%d t=%d p=%d, measured %v", p.Memory, p.Iterations, p.Parallelism, measured)

	if measured < CalibrationTarget && p.Iterations < maxCalibrationIterations {
		t.Errorf("calibration settled at %v, below the %v target, without reaching the iteration "+
			"ceiling (%d of %d). It stopped early on parameters it had itself measured as too "+
			"cheap, which is the failure the calibration target exists to prevent",
			measured, CalibrationTarget, p.Iterations, maxCalibrationIterations)
	}
	if p.Iterations >= maxCalibrationIterations && measured < CalibrationTarget {
		// A host too slow to reach the target at the ceiling is a real state
		// and the code's answer to it is the right one: raise to the ceiling
		// and log. It is not a failure of this test.
		t.Logf("this host cannot reach %v even at %d iterations; the cost is the ceiling",
			CalibrationTarget, maxCalibrationIterations)
	}

	h, err := argon2id.CreateHash("correct-horse-battery-staple", p)
	if err != nil {
		t.Fatalf("CreateHash: %v", err)
	}

	// Fastest of three, for the reason calibration itself uses: a single
	// sample inflated by a busy core would be the one way to pass this without
	// the property holding.
	fastest := time.Duration(1<<63 - 1)
	for range 3 {
		start := time.Now()
		ok, err := Verify("correct-horse-battery-staple", h)
		elapsed := time.Since(start)
		if err != nil || !ok {
			t.Fatalf("Verify: ok=%v err=%v", ok, err)
		}
		if elapsed < fastest {
			fastest = elapsed
		}
	}

	// Half of what calibration measured. The slack absorbs a machine that got
	// quieter in between; what it cannot absorb is Verify doing materially
	// less work than the parameters ask for -- a decode that ignored them, or
	// a comparison that returned before the derivation finished.
	floor := measured / 2
	if fastest < floor {
		t.Fatalf("verification took %v against a calibrated cost of %v. Verify is not doing the "+
			"work the stored parameters describe", fastest, measured)
	}
	t.Logf("verification %v against a calibrated %v", fastest, measured)
}

// TestArgonCalibrationNeverGoesBelowTheFloor pins the half of calibration that
// matters on a slow host: it may raise the cost, never lower it.
func TestArgonCalibrationNeverGoesBelowTheFloor(t *testing.T) {
	p, _ := CalibrateParams(time.Nanosecond)

	if p.Memory != DefaultParams.Memory {
		t.Errorf("memory = %d, want the floor %d", p.Memory, DefaultParams.Memory)
	}
	if p.Iterations < DefaultParams.Iterations {
		t.Errorf("iterations = %d, below the floor %d", p.Iterations, DefaultParams.Iterations)
	}
	if p.Parallelism != DefaultParams.Parallelism {
		t.Errorf("parallelism = %d, want the floor %d", p.Parallelism, DefaultParams.Parallelism)
	}
}

// TestArgonVerifiesAHashMadeWithOlderParameters is the property that makes
// raising the cost safe: existing passwords keep working.
func TestArgonVerifiesAHashMadeWithOlderParameters(t *testing.T) {
	old, err := argon2id.CreateHash("correct-horse-battery-staple", weakParams)
	if err != nil {
		t.Fatalf("CreateHash: %v", err)
	}

	ok, err := Verify("correct-horse-battery-staple", old)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !ok {
		t.Fatal("a hash written with lower parameters no longer verifies")
	}

	ok, err = Verify("not-the-password", old)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if ok {
		t.Fatal("a wrong password verified against an old hash")
	}
}

// TestArgonNeedsRehashDetectsRaisedParameters proves the rehash decision is
// made from the stored hash rather than guessed.
func TestArgonNeedsRehashDetectsRaisedParameters(t *testing.T) {
	strong := &argon2id.Params{Memory: 64 * 1024, Iterations: 9, Parallelism: 4, SaltLength: 16, KeyLength: 32}
	prev := activeParams.Load()
	activeParams.Store(strong)
	t.Cleanup(func() { activeParams.Store(prev) })

	old, err := argon2id.CreateHash("correct-horse-battery-staple", weakParams)
	if err != nil {
		t.Fatalf("CreateHash: %v", err)
	}
	if !NeedsRehash(old) {
		t.Error("NeedsRehash = false for a hash below the active parameters")
	}

	current, err := argon2id.CreateHash("correct-horse-battery-staple", strong)
	if err != nil {
		t.Fatalf("CreateHash: %v", err)
	}
	if NeedsRehash(current) {
		t.Error("NeedsRehash = true for a hash written with the active parameters")
	}
}

// TestLoginRehashesAnOutdatedHash is what turns "the parameters can be raised"
// from a claim into a mechanism: the upgrade happens on the one occasion the
// cleartext password is available.
func TestLoginRehashesAnOutdatedHash(t *testing.T) {
	svc, st := newTestService(t, 24*time.Hour)
	useTestParams(t)

	older := &argon2id.Params{Memory: 8 * 1024, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 16}
	stored, err := argon2id.CreateHash(testPassword, older)
	if err != nil {
		t.Fatalf("CreateHash: %v", err)
	}
	seedUser(t, st, stored)

	runInSession(t, svc, func(ctx context.Context) {
		if _, err := svc.Login(ctx, testUsername, testPassword); err != nil {
			t.Fatalf("Login: %v", err)
		}
	})

	users, err := st.Users().List(context.Background())
	if err != nil {
		t.Fatalf("list users: %v", err)
	}
	if len(users) != 1 {
		t.Fatalf("got %d users, want 1", len(users))
	}
	if users[0].PasswordHash == stored {
		t.Fatal("the stored hash was not upgraded after a login with weaker parameters")
	}
	got, _, _, err := argon2id.DecodeHash(users[0].PasswordHash)
	if err != nil {
		t.Fatalf("DecodeHash: %v", err)
	}
	if got.KeyLength != ActiveParams().KeyLength || got.Memory != ActiveParams().Memory {
		t.Fatalf("upgraded hash uses m=%d k=%d, want m=%d k=%d",
			got.Memory, got.KeyLength, ActiveParams().Memory, ActiveParams().KeyLength)
	}

	// The upgraded record must still accept the same password.
	ok, err := Verify(testPassword, users[0].PasswordHash)
	if err != nil || !ok {
		t.Fatalf("upgraded hash rejects the unchanged password: ok=%v err=%v", ok, err)
	}
}

// TestNextIterationsHandlesAFailedProbe covers the divisor. measureHash returns
// 0 when CreateHash fails, deliberately, so that unusable parameters do not
// read as instant -- but 0 as a divisor yields +Inf, and uint32(+Inf) is
// implementation-defined. Silently landing on either 0 or 0xFFFFFFFF is not an
// acceptable outcome for the code that decides how expensive a stolen password
// hash is to attack.
func TestNextIterationsHandlesAFailedProbe(t *testing.T) {
	const target = 250 * time.Millisecond

	for _, tc := range []struct {
		name     string
		current  uint32
		measured time.Duration
		want     uint32
	}{
		{"failed probe steps by one", 4, 0, 5},
		{"failed probe at the ceiling stays there", maxCalibrationIterations, 0, maxCalibrationIterations},
		// 10 * 1.2 (margin) * 250/125 = 24.
		{"half the target doubles, plus the margin", 10, 125 * time.Millisecond, 24},
		// 10 * 1.2 * 250/300 = 10, which would not advance, so the floor wins.
		{"a ratio that would not advance still steps by one", 10, 300 * time.Millisecond, 11},
		{"an absurdly slow measurement clamps", 10, time.Nanosecond, maxCalibrationIterations},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := nextIterations(tc.current, tc.measured, target)
			if got != tc.want {
				t.Errorf("nextIterations(%d, %v, %v) = %d, want %d",
					tc.current, tc.measured, target, got, tc.want)
			}
		})
	}
}

// TestNextIterationsAlwaysTerminates is the property the search depends on:
// every step advances, and nothing exceeds the ceiling.
func TestNextIterationsAlwaysTerminates(t *testing.T) {
	measurements := []time.Duration{0, time.Nanosecond, time.Millisecond, 249 * time.Millisecond}
	for _, m := range measurements {
		for _, current := range []uint32{1, 4, 100, maxCalibrationIterations - 1, maxCalibrationIterations} {
			got := nextIterations(current, m, 250*time.Millisecond)
			if got > maxCalibrationIterations {
				t.Errorf("nextIterations(%d, %v) = %d, above the ceiling %d",
					current, m, got, maxCalibrationIterations)
			}
			if current < maxCalibrationIterations && got <= current {
				t.Errorf("nextIterations(%d, %v) = %d, which does not advance the search",
					current, m, got)
			}
		}
	}
}
