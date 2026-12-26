// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

// What the automated restore keeps on disk: the snapshot it was given, checked
// before any node is touched, and a record of what it has sent to which node.
//
// The record is the reason the job can be resumed and the reason it never
// wipes after a recovery has been sent: both facts are written down before the
// call they describe, not after it.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

var (
	// ErrSnapshotCorrupt reports an upload that is not a usable etcd snapshot.
	ErrSnapshotCorrupt = errors.New("upgrade: this file is not a usable etcd snapshot")

	// ErrRestoreRefused reports an automated restore that may not start. It
	// wraps a sentence saying why.
	ErrRestoreRefused = errors.New("upgrade: the restore was refused")

	// ErrRestoreDryRun refuses an automated restore on a dry run.
	ErrRestoreDryRun = errors.New("upgrade: this instance runs with --dry-run, so nothing was stored, " +
		"nothing was wiped and nothing was restored")
)

func refused(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRestoreRefused}, args...)...)
}

const (
	// boltMagic opens the first meta page of an etcd database, behind its
	// 16-byte page header.
	boltMagic       = 0xED0CDAED
	boltMagicOffset = 16

	// minSnapshotBytes is two pages at the smallest page size bbolt uses: a
	// database has two meta pages before anything else.
	minSnapshotBytes = 8192
)

// StagedSnapshot is a snapshot that has been checked and written down.
type StagedSnapshot struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`

	// Hashed says the snapshot carries the hash the etcd API appends, and that
	// it matches. One without is a copy of a data directory, and it is restored
	// with the node's integrity check off.
	Hashed bool `json:"hashed"`

	// Cluster says whose Kubernetes objects it holds: "match" for this
	// cluster's, "other" for another authority's, "unknown" when it holds
	// nothing that says.
	Cluster string `json:"cluster,omitempty"`
}

const (
	snapshotOfThisCluster    = "match"
	snapshotOfOtherCluster   = "other"
	snapshotOfUnknownCluster = "unknown"
)

// tailKeeper hashes everything written to it except the last 32 bytes, which it
// keeps.
type tailKeeper struct {
	body  interface{ Write([]byte) (int, error) }
	tail  []byte
	head  []byte
	total int64
}

func (t *tailKeeper) Write(p []byte) (int, error) {
	t.total += int64(len(p))
	if need := boltMagicOffset + 4 - len(t.head); need > 0 {
		t.head = append(t.head, p[:min(need, len(p))]...)
	}
	t.tail = append(t.tail, p...)
	if over := len(t.tail) - sha256.Size; over > 0 {
		if _, err := t.body.Write(t.tail[:over]); err != nil {
			return 0, err
		}
		t.tail = append(t.tail[:0], t.tail[over:]...)
	}
	return len(p), nil
}

// checkSnapshot reads a whole snapshot and says what it is.
//
// What it can check without opening the database: that it is an etcd database
// at all, and for a snapshot taken through the etcd API that the bytes are the
// ones etcd hashed, which is what catches a truncated or damaged download.
func checkSnapshot(r io.Reader, copyTo io.Writer, allowUnhashed bool) (StagedSnapshot, error) {
	whole, body := sha256.New(), sha256.New()
	k := &tailKeeper{body: body}
	if copyTo == nil {
		copyTo = io.Discard
	}
	if _, err := io.Copy(io.MultiWriter(copyTo, whole, k), r); err != nil {
		return StagedSnapshot{}, err
	}

	out := StagedSnapshot{SHA256: hex.EncodeToString(whole.Sum(nil)), Bytes: k.total}
	switch {
	case k.total == 0:
		return StagedSnapshot{}, ErrEmptySnapshot
	case k.total < minSnapshotBytes || binary.LittleEndian.Uint32(k.head[boltMagicOffset:]) != boltMagic:
		return StagedSnapshot{}, fmt.Errorf("%w: it is not an etcd database", ErrSnapshotCorrupt)
	case k.total%512 == sha256.Size:
		if !bytes.Equal(body.Sum(nil), k.tail) {
			return StagedSnapshot{}, fmt.Errorf("%w: its hash does not match its contents, so it is "+
				"damaged", ErrSnapshotCorrupt)
		}
		out.Hashed = true
	case k.total%512 != 0:
		return StagedSnapshot{}, fmt.Errorf("%w: its length fits neither a snapshot nor a database "+
			"file, so it is truncated", ErrSnapshotCorrupt)
	case !allowUnhashed:
		return StagedSnapshot{}, fmt.Errorf("%w: it carries no hash. A file downloaded as a snapshot "+
			"that has none is incomplete; only for a copy of a node's etcd data directory, say that "+
			"the integrity check is to be skipped", ErrSnapshotCorrupt)
	}
	return out, nil
}

// restoreRecord is what has been sent, per cluster.
type restoreRecord struct {
	Snapshot string      `json:"snapshot"`
	Job      model.JobID `json:"job"`

	// Nodes is what the running job has recorded about each node.
	Nodes map[model.MachineID]*restoreNode `json:"nodes"`

	// RecoverySentAt is set before a recovery is asked for and cleared only
	// when the restored cluster has been seen healthy, or an administrator
	// settles it. While it is set, no node of this cluster is wiped.
	RecoverySentAt *time.Time      `json:"recovery_sent_at,omitempty"`
	RecoveryJob    model.JobID     `json:"recovery_job,omitempty"`
	RecoveryTarget model.MachineID `json:"recovery_target,omitempty"`
	// RecoveryBoot is the target's boot time when the recovery was sent.
	RecoveryBoot time.Time `json:"recovery_boot,omitzero"`
}

type restoreNode struct {
	// Labels are the volumes a reset of this node names.
	Labels []string `json:"labels"`

	// BootBefore is the node's own boot time before the reset.
	BootBefore time.Time `json:"boot_before"`

	// ResetSent is set before the reset is sent.
	ResetSent bool `json:"reset_sent"`
}

// RestoreStore keeps staged snapshots and records, one directory per cluster.
type RestoreStore struct {
	dir string
	fs  FileOps

	// instance is this process. A job confirmed by another one wipes nothing:
	// the confirmation was for the cluster as it was then.
	instance string
}

// NewRestoreStore keeps them under dir. The snapshots are cluster secrets; the
// files are written by the data directory's own primitives.
func NewRestoreStore(dir string, ops FileOps) *RestoreStore {
	raw := make([]byte, 12)
	_, _ = rand.Read(raw) // documented never to fail
	return &RestoreStore{dir: dir, fs: ops, instance: hex.EncodeToString(raw)}
}

func (st *RestoreStore) clusterDir(cluster model.ClusterID) (string, error) {
	if !plainClusterID(string(cluster)) {
		return "", fmt.Errorf("upgrade: %q is not a cluster id a restore can be filed under", cluster)
	}
	return filepath.Join(st.dir, string(cluster)), nil
}

const (
	incomingName = "incoming"
	stagedPrefix = "snapshot-"
	stagedSuffix = ".db"
	recordFile   = "record.json"
)

func stagedName(sha string) string { return stagedPrefix + sha + stagedSuffix }

// plainSHA is a hex SHA-256, which is what becomes part of a path.
func plainSHA(sha string) bool {
	b, err := hex.DecodeString(sha)
	return err == nil && len(b) == sha256.Size && sha == strings.ToLower(sha)
}

// stage checks a snapshot while writing it. Nothing is left behind when the
// check fails. Older snapshots of the cluster are removed, except the one a
// restore already under way was started with. The caller holds the cluster, so
// nothing else is writing here.
func (st *RestoreStore) stage(
	cluster model.ClusterID, r io.Reader, allowUnhashed bool, ca []byte, allowOther bool,
) (StagedSnapshot, error) {
	dir, err := st.clusterDir(cluster)
	if err != nil {
		return StagedSnapshot{}, err
	}
	if err := st.removeIncoming(dir); err != nil {
		return StagedSnapshot{}, err
	}

	// The name carries the hash, which is known only at the end, so the file
	// is written under one name and then copied to its own.
	incoming := filepath.Join(dir, incomingName)
	var out StagedSnapshot
	if _, err := st.fs.WriteStream(incoming, func(w io.Writer) (int64, error) {
		s, cerr := checkSnapshot(r, w, allowUnhashed)
		out = s
		return s.Bytes, cerr
	}); err != nil {
		return StagedSnapshot{}, err
	}
	defer func() { _ = st.fs.Remove(incoming) }()

	facts, err := st.inspect(incoming, out)
	if err != nil {
		return StagedSnapshot{}, err
	}
	out.Cluster = facts.cluster(ca)
	if out.Cluster == snapshotOfOtherCluster && !allowOther {
		return StagedSnapshot{}, refused("this snapshot holds the Kubernetes objects of a cluster with " +
			"another certificate authority, so it is of another cluster. If it is this one from " +
			"before its Kubernetes authority was replaced, say so and upload it again")
	}

	src, _, err := st.fs.Open(incoming)
	if err != nil {
		return StagedSnapshot{}, err
	}
	defer src.Close() //nolint:errcheck // read only
	if _, err := st.fs.WriteStream(filepath.Join(dir, stagedName(out.SHA256)), func(w io.Writer) (int64, error) {
		return io.Copy(w, src)
	}); err != nil {
		return StagedSnapshot{}, err
	}

	rec, err := st.load(cluster)
	if err != nil {
		return StagedSnapshot{}, err
	}
	keep := []string{stagedName(out.SHA256)}
	if rec != nil {
		keep = append(keep, stagedName(rec.Snapshot))
	}
	return out, st.removeSnapshots(dir, keep...)
}

// inspect reads the database in a stored file.
func (st *RestoreStore) inspect(path string, snap StagedSnapshot) (etcdFacts, error) {
	f, _, err := st.fs.Open(path)
	if err != nil {
		return etcdFacts{}, err
	}
	defer f.Close() //nolint:errcheck // read only
	ra, ok := f.(io.ReaderAt)
	if !ok {
		return etcdFacts{}, errors.New("upgrade: a stored snapshot cannot be read through to check it")
	}
	size := snap.Bytes
	if snap.Hashed {
		size -= sha256.Size
	}
	return inspectEtcdDB(ra, size)
}

// cluster says whose snapshot it is, against this cluster's Kubernetes
// authority in PEM.
func (f etcdFacts) cluster(ca []byte) string {
	block, _ := pem.Decode(ca)
	switch {
	case len(f.rootCAs) == 0 || block == nil:
		return snapshotOfUnknownCluster
	case slices.ContainsFunc(f.rootCAs, func(c []byte) bool { return bytes.Equal(c, block.Bytes) }):
		return snapshotOfThisCluster
	}
	return snapshotOfOtherCluster
}

func (st *RestoreStore) removeIncoming(dir string) error {
	entries, err := st.fs.List(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name == incomingName || (st.fs.TempPrefix != "" && strings.HasPrefix(e.Name, st.fs.TempPrefix)) {
			if err := st.fs.Remove(filepath.Join(dir, e.Name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// removeSnapshots removes every stored snapshot but the named ones.
func (st *RestoreStore) removeSnapshots(dir string, keep ...string) error {
	entries, err := st.fs.List(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name, stagedPrefix) && !slices.Contains(keep, e.Name) {
			if err := st.fs.Remove(filepath.Join(dir, e.Name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// clean removes everything a restore of this cluster left here.
func (st *RestoreStore) clean(cluster model.ClusterID) error {
	dir, err := st.clusterDir(cluster)
	if err != nil {
		return err
	}
	if err := st.forget(cluster); err != nil {
		return err
	}
	if err := st.removeIncoming(dir); err != nil {
		return err
	}
	return st.removeSnapshots(dir)
}

// open returns a staged snapshot after reading it through once more: what is
// about to be restored has to be what was checked.
func (st *RestoreStore) open(cluster model.ClusterID, sha string) (io.ReadCloser, StagedSnapshot, error) {
	dir, err := st.clusterDir(cluster)
	if err != nil {
		return nil, StagedSnapshot{}, err
	}
	if !plainSHA(sha) {
		return nil, StagedSnapshot{}, refused("%q is not the hash of a stored snapshot", sha)
	}
	path := filepath.Join(dir, stagedName(sha))

	check, _, err := st.fs.Open(path)
	if err != nil {
		return nil, StagedSnapshot{}, refused("the snapshot %.12s is not stored here; upload it again", sha)
	}
	got, err := checkSnapshot(check, nil, true)
	_ = check.Close()
	if err != nil {
		return nil, StagedSnapshot{}, err
	}
	if got.SHA256 != sha {
		return nil, StagedSnapshot{}, fmt.Errorf("%w: the stored file has changed since it was checked",
			ErrSnapshotCorrupt)
	}

	f, _, err := st.fs.Open(path)
	if err != nil {
		return nil, StagedSnapshot{}, err
	}
	return f, got, nil
}

// load reads a cluster's record; nil when there is none. A record that cannot
// be read is an error and never "none": "none" is what allows a wipe.
func (st *RestoreStore) load(cluster model.ClusterID) (*restoreRecord, error) {
	dir, err := st.clusterDir(cluster)
	if err != nil {
		return nil, err
	}
	raw, err := st.fs.ReadFile(filepath.Join(dir, recordFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("upgrade: reading what the last restore sent: %w", err)
	}
	var rec restoreRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("upgrade: the record of the last restore is unreadable, so whether a "+
			"recovery was sent cannot be told: %w", err)
	}
	return &rec, nil
}

func (st *RestoreStore) save(cluster model.ClusterID, rec *restoreRecord) error {
	dir, err := st.clusterDir(cluster)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = st.fs.WriteStream(filepath.Join(dir, recordFile), func(w io.Writer) (int64, error) {
		n, werr := w.Write(raw)
		return int64(n), werr
	})
	return err
}

func (st *RestoreStore) forget(cluster model.ClusterID) error {
	dir, err := st.clusterDir(cluster)
	if err != nil {
		return err
	}
	return st.fs.Remove(filepath.Join(dir, recordFile))
}

// path is where a stored snapshot lies. The caller has had the name checked by
// open.
func (st *RestoreStore) path(cluster model.ClusterID, sha string) string {
	return filepath.Join(st.dir, string(cluster), stagedName(sha))
}
