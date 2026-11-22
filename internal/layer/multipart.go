package layer

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Multipart-Uploads liegen vollständig im Layer:
//   - Index-Bucket "uploads": uploadID → Upload (JSON)
//   - Part-Dateien unter DATA_DIR/uploads/<uploadID>/<partNr>-<id>
//
// Beim Abschluss werden die Parts in eine Temp-Datei zusammengefügt
// (ConcatParts) und wie ein normales Objekt veröffentlicht (Commit);
// anschließend wird der Upload entfernt (DeleteUpload).

var bucketUploads = []byte("uploads")

// Upload ist ein laufender Multipart-Upload.
type Upload struct {
	ID        string         `json:"id"`
	Bucket    string         `json:"bucket"`
	Key       string         `json:"key"`
	Initiated time.Time      `json:"initiated"`
	Template  Entry          `json:"template"` // Metadaten des späteren Objekts
	Parts     map[int32]Part `json:"parts"`
}

// Part ist ein hochgeladener Teil.
type Part struct {
	File     string    `json:"file"`
	Size     int64     `json:"size"`
	ETag     string    `json:"etag"` // inkl. Anführungszeichen
	Checksum string    `json:"checksum,omitempty"`
	Modified time.Time `json:"modified"`
}

func (s *Store) uploadDir(id string) string { return filepath.Join(s.dir, "uploads", id) }

// CreateUpload legt einen Upload an; tmpl enthält die Metadaten des Objekts
// (Content-Type, Metadata, ChecksumAlgorithm/-Type, …).
func (s *Store) CreateUpload(bucket, key string, tmpl Entry, now time.Time) (Upload, error) {
	u := Upload{ID: newID(), Bucket: bucket, Key: key, Initiated: now, Template: tmpl, Parts: map[int32]Part{}}
	if err := os.MkdirAll(s.uploadDir(u.ID), 0o750); err != nil {
		return Upload{}, fmt.Errorf("layer: upload-verzeichnis: %w", err)
	}
	err := s.db.Update(func(tx *bolt.Tx) error { return putUpload(tx, u) })
	if err != nil {
		_ = os.RemoveAll(s.uploadDir(u.ID))
		return Upload{}, err
	}
	return u, nil
}

// GetUpload liefert einen Upload; ok=false, wenn er nicht existiert.
func (s *Store) GetUpload(id string) (u Upload, ok bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		u, ok, err = getUpload(tx, id)
		return err
	})
	return u, ok, err
}

// ErrNoSuchUpload wird geliefert, wenn ein Upload nicht (mehr) existiert.
var ErrNoSuchUpload = fmt.Errorf("layer: upload existiert nicht")

// CommitPart übernimmt st als Part nr des Uploads id. Ein vorhandener Part mit
// gleicher Nummer wird ersetzt.
func (s *Store) CommitPart(id string, nr int32, st *Staged, p Part) (Part, error) {
	p.File = fmt.Sprintf("%05d-%s", nr, newID())
	p.Size = st.Size
	dst := filepath.Join(s.uploadDir(id), p.File)
	var oldFile string
	err := s.db.Update(func(tx *bolt.Tx) error {
		u, ok, err := getUpload(tx, id)
		if err != nil {
			return err
		}
		if !ok {
			return ErrNoSuchUpload
		}
		if err := os.Rename(st.path, dst); err != nil {
			return fmt.Errorf("layer: part ablegen: %w", err)
		}
		if err := syncDir(filepath.Dir(dst)); err != nil {
			_ = os.Rename(dst, st.path)
			return err
		}
		if old, ok := u.Parts[nr]; ok {
			oldFile = old.File
		}
		u.Parts[nr] = p
		if err := putUpload(tx, u); err != nil {
			_ = os.Rename(dst, st.path)
			return err
		}
		return nil
	})
	if err != nil {
		return Part{}, err
	}
	st.path = ""
	if oldFile != "" {
		_ = os.Remove(filepath.Join(s.uploadDir(id), oldFile))
	}
	return p, nil
}

// ConcatParts fügt die angegebenen Parts in dieser Reihenfolge zu einer
// Temp-Datei zusammen. Die Daten laufen zusätzlich durch wrap (z. B. für eine
// Checksummenberechnung); wrap darf nil sein.
func (s *Store) ConcatParts(u Upload, nrs []int32, wrap func(io.Reader) io.Reader) (*Staged, error) {
	readers := make([]io.Reader, 0, len(nrs))
	var files []*os.File
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	for _, nr := range nrs {
		p, ok := u.Parts[nr]
		if !ok {
			return nil, fmt.Errorf("layer: part %d fehlt", nr)
		}
		f, err := os.Open(filepath.Join(s.uploadDir(u.ID), p.File))
		if err != nil {
			return nil, fmt.Errorf("layer: part %d öffnen: %w", nr, err)
		}
		files = append(files, f)
		readers = append(readers, f)
	}
	var r io.Reader = io.MultiReader(readers...)
	if wrap != nil {
		r = wrap(r)
	}
	return s.Stage(r)
}

// DeleteUpload entfernt einen Upload samt Part-Dateien (Abort bzw. nach Complete).
func (s *Store) DeleteUpload(id string) error {
	var existed bool
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketUploads)
		existed = b.Get([]byte(id)) != nil
		return b.Delete([]byte(id))
	})
	if err != nil {
		return err
	}
	if !existed {
		return ErrNoSuchUpload
	}
	return os.RemoveAll(s.uploadDir(id))
}

// ListUploads liefert alle Uploads eines Buckets, sortiert nach Key und
// Startzeit (wie S3).
func (s *Store) ListUploads(bucket string) ([]Upload, error) {
	var out []Upload
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketUploads).ForEach(func(_, v []byte) error {
			var u Upload
			if err := json.Unmarshal(v, &u); err != nil {
				return err
			}
			if u.Bucket == bucket {
				out = append(out, u)
			}
			return nil
		})
	})
	sort.Slice(out, func(i, j int) bool {
		if out[i].Key != out[j].Key {
			return out[i].Key < out[j].Key
		}
		if !out[i].Initiated.Equal(out[j].Initiated) {
			return out[i].Initiated.Before(out[j].Initiated)
		}
		return out[i].ID < out[j].ID
	})
	return out, err
}

// CleanupUploads entfernt Uploads, die vor cutoff gestartet wurden, und
// liefert deren Anzahl.
func (s *Store) CleanupUploads(cutoff time.Time) (int, error) {
	var stale []string
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketUploads).ForEach(func(k, v []byte) error {
			var u Upload
			if err := json.Unmarshal(v, &u); err != nil {
				return err
			}
			if u.Initiated.Before(cutoff) {
				stale = append(stale, string(k))
			}
			return nil
		})
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range stale {
		if err := s.DeleteUpload(id); err == nil {
			n++
		}
	}
	return n, nil
}

func getUpload(tx *bolt.Tx, id string) (Upload, bool, error) {
	v := tx.Bucket(bucketUploads).Get([]byte(id))
	if v == nil {
		return Upload{}, false, nil
	}
	var u Upload
	if err := json.Unmarshal(v, &u); err != nil {
		return Upload{}, false, fmt.Errorf("layer: upload %s defekt: %w", id, err)
	}
	if u.Parts == nil {
		u.Parts = map[int32]Part{}
	}
	return u, true, nil
}

func putUpload(tx *bolt.Tx, u Upload) error {
	v, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return tx.Bucket(bucketUploads).Put([]byte(u.ID), v)
}

// recoverUploads entfernt Upload-Verzeichnisse ohne Index-Eintrag sowie
// Part-Dateien, auf die kein Part verweist.
func (s *Store) recoverUploads() error {
	root := filepath.Join(s.dir, "uploads")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("layer: uploads lesen: %w", err)
	}
	for _, d := range dirs {
		u, ok, err := s.GetUpload(d.Name())
		if err != nil {
			return err
		}
		dir := filepath.Join(root, d.Name())
		if !ok {
			_ = os.RemoveAll(dir)
			continue
		}
		referenced := map[string]bool{}
		for _, p := range u.Parts {
			referenced[p.File] = true
		}
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if !referenced[f.Name()] && !strings.HasPrefix(f.Name(), ".") {
				_ = os.Remove(filepath.Join(dir, f.Name()))
			}
		}
	}
	return nil
}
