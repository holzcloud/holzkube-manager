// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// NodeIdentifier is the name a node goes by in a document and in the keys of the
// conditions about it.
//
// A machine is filed under the UUID its firmware reports. That names the piece
// of hardware for as long as it exists, and the receiver of the documents is
// somebody else's service. It gets this instead: the same for the same node as
// long as the key is the same, and without the key no way back, not even for
// somebody who has a guess at the UUID to check.
func NodeIdentifier(key string, id model.MachineID) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(id))
	return "n_" + hex.EncodeToString(mac.Sum(nil)[:8])
}

// newNodeKey is the random key of one installation's node identifiers.
func newNodeKey() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("alerting: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}
