// Package layer is the local write layer: object data as files under
// DATA_DIR/objects, metadata and tombstones in a bbolt index.
//
// Write flow: Stage (stream the body into a temp file, compute size and MD5)
// → Commit (move the file into place via rename, index entry in a bbolt
// transaction; the file of an overwritten entry is deleted only after a
// successful commit).
//
// The package knows no S3 types; it stores strings.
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

// State of an index entry.
type State string

const (
	// Live: the object is in the layer and overlays a source object with the same name, if any.
	Live State = "live"
	// Tombstone: the object counts as deleted and hides the source object.
	Tombstone State = "tombstone"
)

// Entry is an index entry.
type Entry struct {
	State    State     `json:"state"`
	File     string    `json:"file,omitempty"`
	Size     int64     `json:"size,omitempty"`
	ETag     string    `json:"etag,omitempty"` // including quotes
	Modified time.Time `json:"modified"`

	ContentType        string            `json:"contentType,omitempty"`
	ContentEncoding    string            `json:"contentEncoding,omitempty"`
	ContentDisposition string            `json:"contentDisposition,omitempty"`
	ContentLanguage    string            `json:"contentLanguage,omitempty"`
	CacheControl       string            `json:"cacheControl,omitempty"`
	Expires            string            `json:"expires,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`

	ChecksumAlgorithm string `json:"checksumAlgorithm,omitempty"` // e.g. CRC64NVME
	ChecksumType      string `json:"checksumType,omitempty"`      // FULL_OBJECT / COMPOSITE
	Checksum          string `json:"checksum,omitempty"`

	// PartSizes is set for objects from multipart uploads (GET/HEAD with partNumber).
	PartSizes []int64 `json:"partSizes,omitempty"`
}

var bucketObjects = []byte("objects")

// Store is the local layer.
type Store struct {
	dir string
	db  *bolt.DB
}

// Open opens (or creates) the layer in dir and cleans up leftovers of a
// previous crash.
func Open(dir string) (*Store, error) {
	for _, d := range []string{"objects", "tmp", "uploads"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			return nil, fmt.Errorf("layer: create directory: %w", err)
		}
	}
	db, err := bolt.Open(filepath.Join(dir, "index.db"), 0o640, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("layer: open index: %w", err)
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
		return nil, fmt.Errorf("layer: initialize index: %w", err)
	}
	s := &Store{dir: dir, db: db}
	if err := s.recover(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the index.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) objectPath(file string) string {
	return filepath.Join(s.dir, "objects", file[:2], file)
}

// syncDir flushes directory entries (e.g. after rename) to disk.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("layer: open directory: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("layer: sync directory: %w", err)
	}
	return nil
}

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Get returns the index entry; ok=false if there is none.
func (s *Store) Get(bucket, key string) (e Entry, ok bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		e, ok, err = getEntry(tx, bucket, key)
		return err
	})
	return e, ok, err
}

// OpenObject returns the entry and the opened file of a live object. For a
// tombstone or a missing entry f is nil. If the file is removed by an
// overwrite between lookup and open, the lookup is repeated.
// The caller closes f.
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
			return e, nil, true, fmt.Errorf("layer: open object: %w", err)
		}
	}
	return e, nil, true, fmt.Errorf("layer: object file for %s/%s repeatedly not found", bucket, key)
}

// Staged is a completely received body that is not yet published.
type Staged struct {
	path string
	Size int64
	MD5  string // hex
}

// Discard removes the temp file (no-op after Commit).
func (st *Staged) Discard() {
	if st != nil && st.path != "" {
		_ = os.Remove(st.path)
		st.path = ""
	}
}

// Stage streams r into a temp file and computes size and MD5. Read errors
// (e.g. checksum or signature errors from the reader) are returned
// unchanged; the temp file is removed in that case.
func (s *Store) Stage(r io.Reader) (*Staged, error) {
	f, err := os.CreateTemp(filepath.Join(s.dir, "tmp"), "stage-")
	if err != nil {
		return nil, fmt.Errorf("layer: temp file: %w", err)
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

// Commit publishes st under bucket/key with the metadata from e (State,
// File and Size are set). check, if not nil, is called inside the write
// transaction with the previous entry (old=nil if there is none) and can
// prevent the commit by returning an error.
func (s *Store) Commit(bucket, key string, st *Staged, e Entry, check func(old *Entry) error) (Entry, error) {
	e.State = Live
	e.File = newID()
	e.Size = st.Size
	if e.Modified.IsZero() {
		e.Modified = time.Now().UTC()
	}
	dst := s.objectPath(e.File)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return Entry{}, fmt.Errorf("layer: create directory: %w", err)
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
			return fmt.Errorf("layer: publish object: %w", err)
		}
		// Sync the directory so the index never points to a file that is
		// missing after a crash.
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

// Delete removes bucket/key from the layer. With tombstone=true a tombstone
// remains that hides a source object with the same name. The file of a live
// entry is deleted after the commit.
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

// KeyEntry is a result of Scan.
type KeyEntry struct {
	Key   string
	Entry Entry
}

// Scan returns up to limit entries (live and tombstones) with prefix prefix
// and key > after, sorted bytewise (matches the S3 order).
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
				return fmt.Errorf("layer: entry %s/%s corrupt: %w", bucket, key, err)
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
		return Entry{}, false, fmt.Errorf("layer: entry %s/%s corrupt: %w", bucket, key, err)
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
