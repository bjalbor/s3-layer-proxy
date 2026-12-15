package layer

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"

	bolt "go.etcd.io/bbolt"
)

// recover cleans up on startup:
//   - tmp/ is emptied (aborted uploads),
//   - files in objects/ that no index entry refers to are deleted
//     (crash between rename and commit or before deleting a replaced file).
func (s *Store) recover() error {
	tmp := filepath.Join(s.dir, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return fmt.Errorf("layer: read tmp: %w", err)
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(tmp, e.Name()))
	}

	referenced := map[string]string{} // file -> bucket/key
	err = s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketObjects).ForEachBucket(func(name []byte) error {
			return tx.Bucket(bucketObjects).Bucket(name).ForEach(func(k, v []byte) error {
				var e Entry
				if err := json.Unmarshal(v, &e); err != nil {
					return err
				}
				if e.State == Live {
					referenced[e.File] = string(name) + "/" + string(k)
				}
				return nil
			})
		})
	})
	if err != nil {
		return fmt.Errorf("layer: read index: %w", err)
	}

	removed := 0
	root := filepath.Join(s.dir, "objects")
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if _, ok := referenced[d.Name()]; !ok {
			if err := os.Remove(path); err == nil {
				removed++
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("layer: check objects: %w", err)
	}
	if removed > 0 {
		log.Printf("layer: removed %d orphaned object files", removed)
	}
	// Entries without a file (should not happen thanks to fsync) are only
	// reported: removing them would silently expose the source version.
	for file, key := range referenced {
		if _, err := os.Stat(s.objectPath(file)); err != nil {
			log.Printf("layer: WARNING: object file for %s is missing (%v)", key, err)
		}
	}
	return s.recoverUploads()
}
