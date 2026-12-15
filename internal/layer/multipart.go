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

// Multipart uploads live entirely in the layer:
//   - index bucket "uploads": uploadID → Upload (JSON)
//   - part files under DATA_DIR/uploads/<uploadID>/<partNr>-<id>
//
// On completion the parts are concatenated into a temp file (ConcatParts)
// and published like a regular object (Commit); afterwards the upload is
// removed (DeleteUpload).

var bucketUploads = []byte("uploads")

// Upload is a pending multipart upload.
type Upload struct {
	ID        string         `json:"id"`
	Bucket    string         `json:"bucket"`
	Key       string         `json:"key"`
	Initiated time.Time      `json:"initiated"`
	Template  Entry          `json:"template"` // metadata of the resulting object
	Parts     map[int32]Part `json:"parts"`
}

// Part is an uploaded part.
type Part struct {
	File     string    `json:"file"`
	Size     int64     `json:"size"`
	ETag     string    `json:"etag"` // including quotes
	Checksum string    `json:"checksum,omitempty"`
	Modified time.Time `json:"modified"`
}

func (s *Store) uploadDir(id string) string { return filepath.Join(s.dir, "uploads", id) }

// CreateUpload creates an upload; tmpl holds the metadata of the object
// (Content-Type, Metadata, ChecksumAlgorithm/-Type, …).
func (s *Store) CreateUpload(bucket, key string, tmpl Entry, now time.Time) (Upload, error) {
	u := Upload{ID: newID(), Bucket: bucket, Key: key, Initiated: now, Template: tmpl, Parts: map[int32]Part{}}
	if err := os.MkdirAll(s.uploadDir(u.ID), 0o750); err != nil {
		return Upload{}, fmt.Errorf("layer: upload directory: %w", err)
	}
	err := s.db.Update(func(tx *bolt.Tx) error { return putUpload(tx, u) })
	if err != nil {
		_ = os.RemoveAll(s.uploadDir(u.ID))
		return Upload{}, err
	}
	return u, nil
}

// GetUpload returns an upload; ok=false if it does not exist.
func (s *Store) GetUpload(id string) (u Upload, ok bool, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		u, ok, err = getUpload(tx, id)
		return err
	})
	return u, ok, err
}

// ErrNoSuchUpload is returned if an upload does not exist (any more).
var ErrNoSuchUpload = fmt.Errorf("layer: upload does not exist")

// CommitPart stores st as part nr of upload id. An existing part with the
// same number is replaced.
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
			return fmt.Errorf("layer: store part: %w", err)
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

// ConcatParts concatenates the given parts in this order into a temp file.
// The data also passes through wrap (e.g. for computing a checksum); wrap
// may be nil.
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
			return nil, fmt.Errorf("layer: part %d missing", nr)
		}
		f, err := os.Open(filepath.Join(s.uploadDir(u.ID), p.File))
		if err != nil {
			return nil, fmt.Errorf("layer: open part %d: %w", nr, err)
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

// DeleteUpload removes an upload including its part files (abort or after complete).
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

// ListUploads returns all uploads of a bucket, sorted by key and start time
// (like S3).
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

// CleanupUploads removes uploads started before cutoff and returns their
// number.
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
		return Upload{}, false, fmt.Errorf("layer: upload %s corrupt: %w", id, err)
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

// recoverUploads removes upload directories without an index entry and
// part files that no part refers to.
func (s *Store) recoverUploads() error {
	root := filepath.Join(s.dir, "uploads")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("layer: read uploads: %w", err)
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
