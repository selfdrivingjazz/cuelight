package state

import (
	"encoding/json"

	bolt "go.etcd.io/bbolt"
)

var keyClear = []byte("cache-clear")

// CacheClear is persisted only after the affected directories are synced.
// A repeated request after reconnect must not delete newly cached files.
type CacheClear struct {
	ID                   string
	Reclaimed, Protected int64
}

func (s *Store) LastCacheClear() (result CacheClear, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		if raw := tx.Bucket(metaBucket).Get(keyClear); raw != nil {
			return json.Unmarshal(raw, &result)
		}
		return nil
	})
	return result, err
}

func (s *Store) RecordCacheClear(result CacheClear) error {
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(metaBucket).Put(keyClear, data)
	})
}
