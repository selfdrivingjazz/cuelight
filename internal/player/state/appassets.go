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
var keyManagedAssets = []byte("app-assets-watermark.v2")

// Managed manifests can be a megabyte and change on every tune. Retain
// only the signed identity needed for the replay check, not the file list.
type assetWatermark struct {
	Node, Epoch, Digest, Origin, Signature string
	Generation, Revision                   int64
}

func watermark(e appassets.Envelope) assetWatermark {
	m := e.Manifest
	return assetWatermark{m.Node, m.CredentialEpoch, m.ReleaseDigest, m.AppOrigin, e.Signature, m.Generation, m.Revision}
}

// AcceptAppAssets installs the verified envelope's replay watermark in
// one transaction. A restart always needs a fresh authenticated poll: the
// persisted bytes alone are never authority, even for an identical launch.
func (s *Store) AcceptAppAssets(e appassets.Envelope) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket(metaBucket)
		m := e.Manifest
		if uint64(m.Generation) != readUint64(meta.Get(keyGeneration)) || m.CredentialEpoch != string(meta.Get(keyEpoch)) {
			return errors.New("obsolete app asset binding")
		}
		var prev assetWatermark
		if raw := meta.Get(keyManagedAssets); raw != nil {
			if err := json.Unmarshal(raw, &prev); err != nil {
				return err
			}
		} else if raw := meta.Get(keyAssets); raw != nil {
			legacy, err := appassets.Decode(bytes.NewReader(raw))
			if err != nil {
				return err
			}
			prev = watermark(legacy)
		}
		if prev.Generation == m.Generation && prev.Node == m.Node && prev.Epoch == m.CredentialEpoch {
			if prev.Digest != m.ReleaseDigest || prev.Origin != m.AppOrigin || m.Revision < prev.Revision {
				return errors.New("conflicting app asset revision")
			}
			if m.Revision == prev.Revision {
				if prev.Signature != e.Signature || meta.Get(keyWithdrawn) != nil {
					return errors.New("replayed app asset revision")
				}
				return nil
			}
		}
		key, other, record := keyAssets, keyManagedAssets, any(e)
		if m.V == 2 {
			key, other, record = keyManagedAssets, keyAssets, watermark(e)
		}
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := meta.Delete(keyWithdrawn); err != nil {
			return err
		}
		if err := meta.Delete(other); err != nil {
			return err
		}
		return meta.Put(key, raw)
	})
}

// WithdrawAppAssets retains the last signed revision as a tombstone.
func (s *Store) WithdrawAppAssets() error {
	return s.db.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket(metaBucket)
		if meta.Get(keyAssets) == nil && meta.Get(keyManagedAssets) == nil || meta.Get(keyWithdrawn) != nil {
			return nil
		}
		return meta.Put(keyWithdrawn, []byte{1})
	})
}
