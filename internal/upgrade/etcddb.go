// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package upgrade

// Reading an etcd database far enough to say that it is whole and whose it is.
//
// The file is a B+tree of pages (the on-disk format of bbolt): two meta pages
// with a checksum each, naming the root of a tree of buckets. This walks every
// page reachable from the newer meta page and refuses a file in which one is
// missing, misplaced, reached twice or malformed -- which is what a truncated
// or damaged copy of a data directory looks like, and nothing else checks such
// a copy, because it carries no hash. It changes nothing and reads no freelist.

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/fnv"
	"io"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

const (
	boltPageHeader = 16
	boltElement    = 16
	boltMetaSize   = 64

	boltBranchPage   = 0x01
	boltLeafPage     = 0x02
	boltMetaPage     = 0x04
	boltFreelistPage = 0x10

	boltBucketValue = 0x01
	boltBucketSize  = 16
	boltNoFreelist  = ^uint64(0)

	boltMaxDepth = 64

	// The buckets of an etcd database this reads.
	etcdKeyBucket     = "key"
	etcdMembersBucket = "members"

	kubeRootCASuffix = "/kube-root-ca.crt"
)

// etcdFacts is what the database says about the cluster it was taken from.
type etcdFacts struct {
	// rootCAs are the certificates, in DER, of every kube-root-ca.crt object:
	// the authority of the Kubernetes cluster whose objects these are.
	rootCAs [][]byte

	// members are the etcd members at the time of the snapshot.
	members []Member
}

type boltDB struct {
	r        io.ReaderAt
	pageSize int64
	pages    uint64
	seen     map[uint64]bool
	facts    etcdFacts
	keys     bool
}

func damaged(format string, args ...any) error {
	return fmt.Errorf("%w: the database is damaged: "+format, append([]any{ErrSnapshotCorrupt}, args...)...)
}

type boltMeta struct {
	pageSize, root, freelist, pages, txid uint64
}

func readMeta(r io.ReaderAt, offset int64) (boltMeta, bool) {
	buf := make([]byte, boltPageHeader+boltMetaSize)
	if _, err := r.ReadAt(buf, offset); err != nil {
		return boltMeta{}, false
	}
	le := binary.LittleEndian
	m := buf[boltPageHeader:]
	if le.Uint16(buf[8:])&boltMetaPage == 0 || le.Uint32(m) != boltMagic || le.Uint32(m[4:]) != 2 {
		return boltMeta{}, false
	}
	sum := fnv.New64a()
	_, _ = sum.Write(m[:56])
	if sum.Sum64() != le.Uint64(m[56:]) {
		return boltMeta{}, false
	}
	return boltMeta{
		pageSize: uint64(le.Uint32(m[8:])), root: le.Uint64(m[16:]), freelist: le.Uint64(m[32:]),
		pages: le.Uint64(m[40:]), txid: le.Uint64(m[48:]),
	}, true
}

// inspectEtcdDB walks the database in the first size bytes of r.
func inspectEtcdDB(r io.ReaderAt, size int64) (etcdFacts, error) {
	best, found := readMeta(r, 0)
	// The second meta page is one page in, and the page size is in the meta
	// that may be the damaged one.
	for ps := int64(1024); ps <= 65536; ps *= 2 {
		m, ok := readMeta(r, ps)
		if ok && m.pageSize == uint64(ps) && (!found || m.txid > best.txid) {
			best, found = m, true
		}
	}
	if !found {
		return etcdFacts{}, damaged("neither of its meta pages is readable")
	}
	ps := int64(best.pageSize) //nolint:gosec // bounded just below
	if best.pageSize < 1024 || best.pageSize > 65536 || best.pageSize&(best.pageSize-1) != 0 {
		return etcdFacts{}, damaged("its page size is %d", best.pageSize)
	}
	if best.pages < 3 || best.pages > uint64(size/ps) { //nolint:gosec // size is not negative
		return etcdFacts{}, damaged("it names %d pages and the file holds %d, so it is truncated",
			best.pages, size/ps)
	}
	db := &boltDB{r: r, pageSize: ps, pages: best.pages, seen: map[uint64]bool{0: true, 1: true}}

	if best.freelist != boltNoFreelist {
		page, err := db.page(best.freelist)
		if err != nil {
			return etcdFacts{}, err
		}
		if binary.LittleEndian.Uint16(page[8:]) != boltFreelistPage {
			return etcdFacts{}, damaged("page %d is not the free list", best.freelist)
		}
	}
	if err := db.tree(best.root, "", 0); err != nil {
		return etcdFacts{}, err
	}
	if !db.keys {
		return etcdFacts{}, fmt.Errorf("%w: it is a database, and not an etcd one", ErrSnapshotCorrupt)
	}
	return db.facts, nil
}

// page reads one page with its overflow, and marks it used.
func (db *boltDB) page(id uint64) ([]byte, error) {
	if id < 2 || id >= db.pages {
		return nil, damaged("page %d is outside the file", id)
	}
	head := make([]byte, boltPageHeader)
	at := int64(id) * db.pageSize //nolint:gosec // id is below the file's page count
	if _, err := db.r.ReadAt(head, at); err != nil {
		return nil, damaged("page %d cannot be read: %v", id, err)
	}
	if got := binary.LittleEndian.Uint64(head); got != id {
		return nil, damaged("page %d says it is page %d", id, got)
	}
	n := uint64(binary.LittleEndian.Uint32(head[12:])) + 1
	if n > db.pages-id {
		return nil, damaged("page %d runs past the end of the file", id)
	}
	for i := id; i < id+n; i++ {
		if db.seen[i] {
			return nil, damaged("page %d is used twice", i)
		}
		db.seen[i] = true
	}
	page := make([]byte, int64(n)*db.pageSize) //nolint:gosec // bounded by the file's size
	if _, err := db.r.ReadAt(page, at); err != nil {
		return nil, damaged("page %d cannot be read: %v", id, err)
	}
	return page, nil
}

// slice is page[from:from+length], or an error when that is outside.
func slice(page []byte, from, length uint64) ([]byte, error) {
	if from > uint64(len(page)) || length > uint64(len(page))-from {
		return nil, damaged("an entry points outside its page")
	}
	return page[from : from+length], nil
}

func (db *boltDB) tree(id uint64, bucket string, depth int) error {
	page, err := db.page(id)
	if err != nil {
		return err
	}
	return db.node(page, bucket, depth)
}

func (db *boltDB) node(page []byte, bucket string, depth int) error {
	if depth > boltMaxDepth {
		return damaged("its tree is deeper than %d", boltMaxDepth)
	}
	if len(page) < boltPageHeader {
		return damaged("a page is too short")
	}
	le := binary.LittleEndian
	flags, count := le.Uint16(page[8:]), uint64(le.Uint16(page[10:]))
	if flags != boltBranchPage && flags != boltLeafPage {
		return damaged("a page of the tree is neither a branch nor a leaf")
	}
	var last []byte
	for i := range count {
		at := boltPageHeader + i*boltElement
		e, err := slice(page, at, boltElement)
		if err != nil {
			return err
		}
		var key, value []byte
		if flags == boltBranchPage {
			key, err = slice(page, at+uint64(le.Uint32(e)), uint64(le.Uint32(e[4:])))
		} else {
			from, klen := at+uint64(le.Uint32(e[4:])), uint64(le.Uint32(e[8:]))
			if key, err = slice(page, from, klen); err == nil {
				value, err = slice(page, from+klen, uint64(le.Uint32(e[12:])))
			}
		}
		if err != nil {
			return err
		}
		if i > 0 && bytes.Compare(last, key) >= 0 {
			return damaged("its keys are out of order")
		}
		last = key

		switch {
		case flags == boltBranchPage:
			err = db.tree(le.Uint64(e[8:]), bucket, depth+1)
		case le.Uint32(e)&boltBucketValue != 0:
			err = db.bucket(string(key), value, depth+1)
		default:
			db.entry(bucket, value)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (db *boltDB) bucket(name string, value []byte, depth int) error {
	if len(value) < boltBucketSize {
		return damaged("a bucket is too short")
	}
	if name == etcdKeyBucket {
		db.keys = true
	}
	if root := binary.LittleEndian.Uint64(value); root != 0 {
		return db.tree(root, name, depth)
	}
	// A small bucket lives inside its parent's page.
	return db.node(value[boltBucketSize:], name, depth)
}

// entry looks at one value for what it says about the cluster.
func (db *boltDB) entry(bucket string, value []byte) {
	switch bucket {
	case etcdKeyBucket:
		key, val := keyValue(value)
		if !strings.HasPrefix(key, "/registry/configmaps/") || !strings.HasSuffix(key, kubeRootCASuffix) {
			return
		}
		for rest := val; ; {
			i := bytes.Index(rest, []byte("-----BEGIN CERTIFICATE-----"))
			if i < 0 {
				return
			}
			block, after := pem.Decode(rest[i:])
			if block == nil {
				return
			}
			db.facts.rootCAs = append(db.facts.rootCAs, block.Bytes)
			rest = after
		}
	case etcdMembersBucket:
		var m struct {
			Name     string   `json:"name"`
			PeerURLs []string `json:"peerURLs"`
		}
		if json.Unmarshal(value, &m) == nil && (m.Name != "" || len(m.PeerURLs) > 0) {
			// An etcd member's name is its node's hostname on Talos.
			db.facts.members = append(db.facts.members, Member{Name: m.Name, Hostname: m.Name, PeerURLs: m.PeerURLs})
		}
	}
}

// keyValue reads the key and the value out of an etcd key-value record.
func keyValue(b []byte) (string, []byte) {
	var key string
	var val []byte
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			break
		}
		b = b[n:]
		if typ == protowire.BytesType && (num == 1 || num == 5) {
			v, m := protowire.ConsumeBytes(b)
			if m < 0 {
				break
			}
			if num == 1 {
				key = string(v)
			} else {
				val = v
			}
			b = b[m:]
			continue
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			break
		}
		b = b[m:]
	}
	return key, val
}
