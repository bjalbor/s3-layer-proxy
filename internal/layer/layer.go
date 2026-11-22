// Package layer ist der lokale Schreib-Layer: Objektdaten als Dateien unter
// DATA_DIR/objects, Metadaten und Tombstones in einem bbolt-Index.
//
// Ablauf beim Schreiben: Stage (Body in Temp-Datei streamen, Größe und MD5
// berechnen) → Commit (Datei per rename an ihren Platz, Index-Eintrag in einer
// bbolt-Transaktion; die Datei eines überschriebenen Eintrags wird erst nach
// erfolgreichem Commit gelöscht).
//
// Das Paket kennt keine S3-Typen; es speichert Strings.
package layer

import (
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// State eines Index-Eintrags.
type State string

const (
	// Live: Objekt liegt im Layer und überdeckt ein evtl. gleichnamiges Quellobjekt.
	Live State = "live"
	// Tombstone: Objekt gilt als gelöscht und verdeckt das Quellobjekt.
	Tombstone State = "tombstone"
)

// Entry ist ein Index-Eintrag.
type Entry struct {
	State    State     `json:"state"`
	File     string    `json:"file,omitempty"`
	Size     int64     `json:"size,omitempty"`
	ETag     string    `json:"etag,omitempty"` // inkl. Anführungszeichen
	Modified time.Time `json:"modified"`

	ContentType        string            `json:"contentType,omitempty"`
	ContentEncoding    string            `json:"contentEncoding,omitempty"`
	ContentDisposition string            `json:"contentDisposition,omitempty"`
	ContentLanguage    string            `json:"contentLanguage,omitempty"`
	CacheControl       string            `json:"cacheControl,omitempty"`
	Expires            string            `json:"expires,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`

	ChecksumAlgorithm string `json:"checksumAlgorithm,omitempty"` // z. B. CRC64NVME
	ChecksumType      string `json:"checksumType,omitempty"`      // FULL_OBJECT / COMPOSITE
	Checksum          string `json:"checksum,omitempty"`

	// PartSizes ist bei Objekten aus Multipart-Uploads gesetzt (GET/HEAD mit partNumber).
	PartSizes []int64 `json:"partSizes,omitempty"`
}

var bucketObjects = []byte("objects")

// Store ist der lokale Layer.
type Store struct {
	dir string
	db  *bolt.DB
}

// Open öffnet (bzw. legt an) den Layer in dir und räumt Reste eines
// vorherigen Absturzes auf.
func Open(dir string) (*Store, error) {
	for _, d := range []string{"objects", "tmp", "uploads"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			return nil, fmt.Errorf("layer: verzeichnis anlegen: %w", err)
		}
	}
	db, err := bolt.Open(filepath.Join(dir, "index.db"), 0o640, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("layer: index öffnen: %w", err)
	}
	err = db.Update(func(tx *bolt.Tx) error {
		if _, err := tx.CreateBucketIfNotExists(bucketObjects); err != nil {
			return err
		}
		_, err := tx.CreateBucketIfNotExists(bucketUploads)
		return err
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("layer: index initialisieren: %w", err)
	}
	s := &Store{dir: dir, db: db}
	if err := s.recover(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close schließt den Index.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) objectPath(file string) string {
	return filepath.Join(s.dir, "objects", file[:2], file)
}

// syncDir schreibt Verzeichniseinträge (z. B. nach rename) auf die Platte.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("layer: verzeichnis öffnen: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("layer: verzeichnis sichern: %w", err)
	}
	return nil
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Get liefert den Index-Eintrag; ok=false, wenn es keinen gibt.
func (s *Store) Get(bucket, key string) (e Entry, ok bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		e, ok, err = getEntry(tx, bucket, key)
		return err
	})
	return e, ok, err
}

// OpenObject liefert Eintrag und geöffnete Datei eines Live-Objekts. Bei einem
// Tombstone oder fehlendem Eintrag ist f nil. Wird die Datei zwischen Lookup
// und Öffnen durch ein Überschreiben entfernt, wird erneut nachgeschlagen.
// Der Aufrufer schließt f.
func (s *Store) OpenObject(bucket, key string) (e Entry, f *os.File, ok bool, err error) {
	for attempt := 0; attempt < 5; attempt++ {
		e, ok, err = s.Get(bucket, key)
		if err != nil || !ok || e.State != Live {
			return e, nil, ok, err
		}
		f, err = os.Open(s.objectPath(e.File))
		if err == nil {
			return e, f, true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return e, nil, true, fmt.Errorf("layer: objekt öffnen: %w", err)
		}
	}
	return e, nil, true, fmt.Errorf("layer: objektdatei für %s/%s wiederholt nicht gefunden", bucket, key)
}

// Staged ist ein vollständig empfangener, noch nicht veröffentlichter Body.
type Staged struct {
	path string
	Size int64
	MD5  string // hex
}

// Discard entfernt die Temp-Datei (no-op nach Commit).
func (st *Staged) Discard() {
	if st != nil && st.path != "" {
		_ = os.Remove(st.path)
		st.path = ""
	}
}

// Stage streamt r in eine Temp-Datei und berechnet Größe und MD5. Fehler beim
// Lesen (z. B. Checksummen- oder Signaturfehler aus dem Reader) werden
// unverändert zurückgegeben; die Temp-Datei wird dann entfernt.
func (s *Store) Stage(r io.Reader) (*Staged, error) {
	f, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "stage-")
	if err != nil {
		return nil, fmt.Errorf("layer: temp-datei: %w", err)
	}
	st := &Staged{path: f.Name()}
	h := md5.New()
	n, err := io.Copy(io.MultiWriter(f, h), r)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		st.Discard()
		return nil, err
	}
	st.Size = n
	st.MD5 = hex.EncodeToString(h.Sum(nil))
	return st, nil
}

// Commit veröffentlicht st unter bucket/key mit den Metadaten aus e (State,
// File und Size werden gesetzt). check wird – sofern nicht nil – innerhalb der
// Schreibtransaktion mit dem bisherigen Eintrag aufgerufen (old=nil, wenn
// keiner existiert) und kann den Commit mit einem Fehler verhindern.
func (s *Store) Commit(bucket, key string, st *Staged, e Entry, check func(old *Entry) error) (Entry, error) {
	e.State = Live
	e.File = newID()
	e.Size = st.Size
	if e.Modified.IsZero() {
		e.Modified = time.Now().UTC()
	}
	dst := s.objectPath(e.File)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return Entry{}, fmt.Errorf("layer: verzeichnis anlegen: %w", err)
	}

	var oldFile string
	err := s.db.Update(func(tx *bolt.Tx) error {
		old, ok, err := getEntry(tx, bucket, key)
		if err != nil {
			return err
		}
		if check != nil {
			var p *Entry
			if ok {
				p = &old
			}
			if err := check(p); err != nil {
				return err
			}
		}
		if err := os.Rename(st.path, dst); err != nil {
			return fmt.Errorf("layer: objekt veröffentlichen: %w", err)
		}
		// Verzeichnis sichern, damit der Index nie auf eine nach einem
		// Absturz fehlende Datei zeigt.
		if err := syncDir(filepath.Dir(dst)); err != nil {
			_ = os.Rename(dst, st.path)
			return err
		}
		if err := putEntry(tx, bucket, key, e); err != nil {
			_ = os.Rename(dst, st.path)
			return err
		}
		if ok && old.State == Live {
			oldFile = old.File
		}
		return nil
	})
	if err != nil {
		return Entry{}, err
	}
	st.path = ""
	if oldFile != "" {
		_ = os.Remove(s.objectPath(oldFile))
	}
	return e, nil
}

// Delete entfernt bucket/key aus dem Layer. Mit tombstone=true bleibt ein
// Tombstone zurück, der ein gleichnamiges Quellobjekt verdeckt. Die Datei
// eines Live-Eintrags wird nach dem Commit gelöscht.
func (s *Store) Delete(bucket, key string, tombstone bool) error {
	var oldFile string
	err := s.db.Update(func(tx *bolt.Tx) error {
		old, ok, err := getEntry(tx, bucket, key)
		if err != nil {
			return err
		}
		if ok && old.State == Live {
			oldFile = old.File
		}
		if tombstone {
			return putEntry(tx, bucket, key, Entry{State: Tombstone, Modified: time.Now().UTC()})
		}
		if !ok {
			return nil
		}
		return tx.Bucket(bucketObjects).Bucket([]byte(bucket)).Delete([]byte(key))
	})
	if err != nil {
		return err
	}
	if oldFile != "" {
		_ = os.Remove(s.objectPath(oldFile))
	}
	return nil
}

// KeyEntry ist ein Ergebnis von Scan.
type KeyEntry struct {
	Key   string
	Entry Entry
}

// Scan liefert bis zu limit Einträge (live und Tombstones) mit Präfix prefix
// und Key > after, bytewise sortiert (entspricht der S3-Sortierung).
func (s *Store) Scan(bucket, prefix, after string, limit int) ([]KeyEntry, error) {
	var out []KeyEntry
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketObjects).Bucket([]byte(bucket))
		if b == nil {
			return nil
		}
		start := prefix
		if after > start {
			start = after
		}
		c := b.Cursor()
		for k, v := c.Seek([]byte(start)); k != nil && len(out) < limit; k, v = c.Next() {
			key := string(k)
			if !strings.HasPrefix(key, prefix) {
				break
			}
			if key <= after {
				continue
			}
			var e Entry
			if err := json.Unmarshal(v, &e); err != nil {
				return fmt.Errorf("layer: eintrag %s/%s defekt: %w", bucket, key, err)
			}
			out = append(out, KeyEntry{Key: key, Entry: e})
		}
		return nil
	})
	return out, err
}

func getEntry(tx *bolt.Tx, bucket, key string) (Entry, bool, error) {
	b := tx.Bucket(bucketObjects).Bucket([]byte(bucket))
	if b == nil {
		return Entry{}, false, nil
	}
	v := b.Get([]byte(key))
	if v == nil {
		return Entry{}, false, nil
	}
	var e Entry
	if err := json.Unmarshal(v, &e); err != nil {
		return Entry{}, false, fmt.Errorf("layer: eintrag %s/%s defekt: %w", bucket, key, err)
	}
	return e, true, nil
}

func putEntry(tx *bolt.Tx, bucket, key string, e Entry) error {
	b, err := tx.Bucket(bucketObjects).CreateBucketIfNotExists([]byte(bucket))
	if err != nil {
		return err
	}
	v, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return b.Put([]byte(key), v)
}
