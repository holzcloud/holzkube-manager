// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

// Restoring etcd from a snapshot: the second half of the no-quorum fallback.
//
// The README said for a long time that this product "takes etcd snapshots and
// does not restore them", and that sentence was the largest single gap in it: a
// backup that cannot be replayed is a file, not a recovery.
//
// A restore is two calls and they are deliberately not one. EtcdRecover uploads
// the snapshot and changes nothing. BootstrapFromSnapshot then starts etcd from
// the uploaded file, which a node does only while its etcd data directory is
// empty: it replaces nothing. Emptying it -- wiping the EPHEMERAL partition of
// every control-plane node -- is not done here but by the automated restore
// (restorejob.go). Keeping the two calls apart is what lets an upload fail without having touched
// the cluster, and it is also what makes the half-done state nameable: a
// snapshot uploaded and never recovered from is a cluster running its old data
// while somebody believes it was restored.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// ErrNotControlPlane reports a restore aimed at a node that has no etcd.
var ErrNotControlPlane = errors.New("upgrade: only a control-plane node has an etcd to restore")

// ErrEtcdDataPresent reports a restore aimed at a node that still has etcd data,
// which a real node refuses to recover over.
var ErrEtcdDataPresent = errors.New("upgrade: this node still has etcd data, and Talos restores a " +
	"snapshot only onto an empty one, so nothing was uploaded and nothing changed. Use the automated " +
	"restore, or first wipe the EPHEMERAL partition of every control-plane node, for each of them: " +
	"talosctl -n <node> reset --graceful=false --reboot --system-labels-to-wipe=EPHEMERAL " +
	"(it destroys everything in that partition, including etcd and the local data of workloads); " +
	"then restore onto one of them")

// ErrEmptySnapshot reports a snapshot with no bytes in it.
//
// It is checked here rather than left to the node because a zero-length file
// looks like a backup in a directory listing, and an operator who reaches for
// one has already lost the cluster it was meant to save. Failing before the
// upload says so while there is still something to say it about.
var ErrEmptySnapshot = errors.New("upgrade: the snapshot is empty, which is not a snapshot")

// RestoreRequest is one restore.
type RestoreRequest struct {
	// Snapshot is the database to restore. It is a reader and not bytes
	// because an etcd database is as large as it is, and holding somebody's
	// cluster in this process's memory to hand it over is a size limit nobody
	// chose.
	Snapshot io.Reader

	// Role is the target node's role, checked before anything is sent.
	Role model.MachineRole

	// SkipHashCheck turns off the snapshot's own integrity check on the node.
	//
	// It exists for exactly one case and it is the case an operator is most
	// likely to be in: a snapshot copied off a node's data directory rather
	// than taken through the etcd API has no hash to check, and that is what
	// you are left with on a cluster that had already lost quorum (see
	// talos.SnapshotNotice). Passing it for an API-taken snapshot turns off the
	// one check that would have caught a truncated upload.
	SkipHashCheck bool
}

// Restore uploads a snapshot to a control-plane node with no etcd data and
// starts etcd from it.
//
// It returns the number of bytes uploaded, for the same reason Snapshot does:
// a transfer that moved nothing and reported success is the failure worth
// catching.
func Restore(ctx context.Context, cc *talos.ClusterClient, req RestoreRequest) (int64, error) {
	if req.Role != model.RoleControlPlane {
		return 0, fmt.Errorf("%w, and this node is %s", ErrNotControlPlane, req.Role)
	}
	if req.Snapshot == nil {
		return 0, ErrEmptySnapshot
	}

	// One byte, read before anything is sent, so an empty snapshot is refused
	// here rather than by the node.
	//
	// The difference is what an operator is told. A node refuses an empty
	// upload with a transport error naming an RPC, which reads like the node
	// is broken; this reads like the file is. And a test asserted the refusal
	// happened before the upload while the code was refusing after it, which
	// is how this was found.
	//
	// One byte and not the whole thing: the alternative is buffering the
	// database to find out how big it is, which is the memory cost this
	// signature exists to avoid.
	first := make([]byte, 1)
	switch n, err := io.ReadFull(req.Snapshot, first); {
	case errors.Is(err, io.EOF), n == 0 && err == nil:
		return 0, ErrEmptySnapshot
	case err != nil && !errors.Is(err, io.ErrUnexpectedEOF):
		return 0, fmt.Errorf("reading the snapshot: %w", err)
	}

	// Asked before the upload: a node with etcd data refuses the bootstrap, and
	// by then the whole database would have been sent for nothing.
	present, err := cc.HasEtcdData(ctx)
	if err != nil {
		return 0, fmt.Errorf("checking that the node's etcd data directory is empty, "+
			"so nothing was uploaded: %w", err)
	}
	if present {
		return 0, ErrEtcdDataPresent
	}

	// Counted on the way past. The byte already read goes back in front, so
	// what the node receives is the whole file and the count is the whole
	// file's length.
	counted := &countingReader{r: io.MultiReader(bytes.NewReader(first), req.Snapshot)}

	// No class deadline on the upload: ClassUpload carries none, because a
	// total deadline here is a bound on how large somebody's etcd is allowed
	// to be. What bounds it is the acknowledgement at the end.
	if err := cc.EtcdRecover(ctx, counted); err != nil {
		return counted.n, fmt.Errorf("uploading the snapshot: %w", err)
	}
	if counted.n == 0 {
		// Unreachable through the check above, and kept because it is the
		// condition the bootstrap below must never run under: starting etcd
		// from nothing is the one outcome worse than not restoring at all.
		return 0, ErrEmptySnapshot
	}

	bootCtx, cancel, err := talos.WithClassDeadline(ctx, talos.MethodBootstrap)
	if err != nil {
		return counted.n, err
	}
	defer cancel()

	if err := cc.BootstrapFromSnapshot(bootCtx, req.SkipHashCheck); err != nil {
		// Named, because this is the half-done state: the snapshot is on the
		// node and nothing was started from it. An operator who is told only
		// "restore failed" cannot tell that from a half-restored cluster.
		return counted.n, fmt.Errorf("the snapshot was uploaded and etcd was not started from "+
			"it: %w", err)
	}
	return counted.n, nil
}

// countingReader counts what passes through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
