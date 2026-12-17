package state

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/selfdrivingjazz/cuelight/internal/appassets"
	bolt "go.etcd.io/bbolt"
)

var keyAssets = []byte("app-assets.v1")
var keyWithdrawn = []byte("app-assets-withdrawn")

// AcceptAppAssets installs a verified envelope and its replay watermark in
// one transaction. A restart always needs a fresh authenticated poll: the
// persisted bytes alone are never authority, even for an identical launch.
func (s *Store) AcceptAppAssets(e appassets.Envelope) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket(metaBucket)
		m := e.Manifest
		if uint64(m.Generation) != readUint64(meta.Get(keyGeneration)) || m.CredentialEpoch != string(meta.Get(keyEpoch)) {
			return errors.New("obsolete app asset binding")
		}
		if raw := meta.Get(keyAssets); raw != nil {
			prev, err := appassets.Decode(bytes.NewReader(raw))
			if err != nil {
				return err
			}
			p := prev.Manifest
			if p.Generation == m.Generation && p.Node == m.Node && p.CredentialEpoch == m.CredentialEpoch {
				if p.ReleaseDigest != m.ReleaseDigest || p.AppOrigin != m.AppOrigin || m.Revision < p.Revision {
					return errors.New("conflicting app asset revision")
				}
				if m.Revision == p.Revision {
					if prev.Signature != e.Signature || meta.Get(keyWithdrawn) != nil {
						return errors.New("replayed app asset revision")
					}
					return nil
				}
			}
		}
		raw, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if err := meta.Delete(keyWithdrawn); err != nil {
			return err
		}
		return meta.Put(keyAssets, raw)
	})
}

// WithdrawAppAssets retains the last signed revision as a tombstone.
func (s *Store) WithdrawAppAssets() error {
	return s.db.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket(metaBucket)
		if meta.Get(keyAssets) == nil || meta.Get(keyWithdrawn) != nil {
			return nil
		}
		return meta.Put(keyWithdrawn, []byte{1})
	})
}
