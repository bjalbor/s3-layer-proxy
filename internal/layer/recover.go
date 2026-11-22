package layer

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"

	bolt "go.etcd.io/bbolt"
)

// recover räumt beim Start auf:
//   - tmp/ wird geleert (abgebrochene Uploads),
//   - Dateien in objects/, auf die kein Index-Eintrag verweist, werden gelöscht
//     (Absturz zwischen rename und Commit oder vor dem Löschen einer ersetzten Datei).
func (s *Store) recover() error {
	tmp := filepath.Join(s.dir, "tmp")
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return fmt.Errorf("layer: tmp lesen: %w", err)
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(tmp, e.Name()))
	}

	referenced := map[string]string{} // Datei -> bucket/key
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
		return fmt.Errorf("layer: index lesen: %w", err)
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
		return fmt.Errorf("layer: objekte prüfen: %w", err)
	}
	if removed > 0 {
		log.Printf("layer: %d verwaiste Objektdateien entfernt", removed)
	}
	// Einträge ohne Datei (sollte dank fsync nicht vorkommen) werden nur
	// gemeldet: Entfernen würde stillschweigend die Quellversion sichtbar machen.
	for file, key := range referenced {
		if _, err := os.Stat(s.objectPath(file)); err != nil {
			log.Printf("layer: WARNUNG: objektdatei für %s fehlt (%v)", key, err)
		}
	}
	return s.recoverUploads()
}
