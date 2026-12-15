package layer

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func openStore(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func put(t *testing.T, s *Store, bucket, key, data string) Entry {
	t.Helper()
	st, err := s.Stage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.Commit(bucket, key, st, Entry{ETag: `"` + st.MD5 + `"`, ContentType: "text/plain"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func read(t *testing.T, s *Store, bucket, key string) (Entry, string, bool) {
	t.Helper()
	e, f, ok, err := s.OpenObject(bucket, key)
	if err != nil {
		t.Fatal(err)
	}
	if f == nil {
		return e, "", ok
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	return e, string(b), ok
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(filepath.Join(dir, "objects"), func(_ string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func TestPutGetOverwrite(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)

	e := put(t, s, "b", "a/../x", "one")
	sum := md5.Sum([]byte("one"))
	if e.State != Live || e.Size != 3 || e.ETag != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("unexpected entry: %+v", e)
	}
	got, data, _ := read(t, s, "b", "a/../x")
	if data != "one" || got.ContentType != "text/plain" {
		t.Fatalf("read: %q %+v", data, got)
	}

	put(t, s, "b", "a/../x", "two, longer")
	_, data, _ = read(t, s, "b", "a/../x")
	if data != "two, longer" {
		t.Fatalf("after overwrite: %q", data)
	}
	if n := countFiles(t, dir); n != 1 {
		t.Fatalf("old file not removed: %d files", n)
	}

	// the same key in another bucket is independent
	if _, _, ok := read(t, s, "other", "a/../x"); ok {
		t.Fatal("entry must exist only in its own bucket")
	}
}

func TestDeleteAndTombstone(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)

	put(t, s, "b", "k", "data")
	if err := s.Delete("b", "k", true); err != nil {
		t.Fatal(err)
	}
	e, f, ok, err := s.OpenObject("b", "k")
	if err != nil || !ok || f != nil || e.State != Tombstone {
		t.Fatalf("expected tombstone: %+v ok=%v f=%v err=%v", e, ok, f, err)
	}
	if n := countFiles(t, dir); n != 0 {
		t.Fatalf("file not removed after tombstone: %d", n)
	}

	// PUT lifts the tombstone
	put(t, s, "b", "k", "new")
	if _, data, _ := read(t, s, "b", "k"); data != "new" {
		t.Fatalf("after new PUT: %q", data)
	}

	// Delete without tombstone removes the entry entirely
	if err := s.Delete("b", "k", false); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Get("b", "k"); ok {
		t.Fatal("entry should be removed")
	}
	// Delete on a missing entry is not an error
	if err := s.Delete("b", "missing", false); err != nil {
		t.Fatal(err)
	}
}

func TestStageReaderError(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	boom := errors.New("wrong checksum")
	_, err := s.Stage(io.MultiReader(strings.NewReader("part"), errReader{boom}))
	if !errors.Is(err, boom) {
		t.Fatalf("expected the reader error, got %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "tmp"))
	if len(entries) != 0 {
		t.Fatalf("temp file not removed: %d", len(entries))
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestCommitCheckPreventsWrite(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	put(t, s, "b", "k", "old")

	st, _ := s.Stage(strings.NewReader("new"))
	defer st.Discard()
	denied := errors.New("precondition failed")
	_, err := s.Commit("b", "k", st, Entry{}, func(old *Entry) error {
		if old == nil || old.State != Live {
			t.Errorf("old entry missing: %+v", old)
		}
		return denied
	})
	if !errors.Is(err, denied) {
		t.Fatalf("expected the error from check: %v", err)
	}
	if _, data, _ := read(t, s, "b", "k"); data != "old" {
		t.Fatalf("object was replaced despite check error: %q", data)
	}
}

func TestRecover(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, "b", "stays", "data")
	_ = s.Close()

	// simulate a crash: temp file and orphaned object file
	_ = os.WriteFile(filepath.Join(dir, "tmp", "stage-123"), []byte("x"), 0o640)
	_ = os.MkdirAll(filepath.Join(dir, "objects", "ff"), 0o750)
	_ = os.WriteFile(filepath.Join(dir, "objects", "ff", "ffffffffffffffffffffffffffffffff"), []byte("x"), 0o640)

	s = openStore(t, dir)
	if entries, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(entries) != 0 {
		t.Errorf("tmp not emptied")
	}
	if n := countFiles(t, dir); n != 1 {
		t.Errorf("orphaned file not removed: %d files", n)
	}
	if _, data, _ := read(t, s, "b", "stays"); data != "data" {
		t.Errorf("valid object damaged: %q", data)
	}
}

func TestScan(t *testing.T) {
	s := openStore(t, t.TempDir())
	for _, k := range []string{"a/1", "a/2", "a/3", "ab", "b/1"} {
		put(t, s, "b", k, k)
	}
	_ = s.Delete("b", "a/2", true)
	keys := func(es []KeyEntry) string {
		var ks []string
		for _, e := range es {
			ks = append(ks, e.Key+":"+string(e.Entry.State))
		}
		return strings.Join(ks, ",")
	}
	cases := []struct {
		prefix, after string
		limit         int
		want          string
	}{
		{"", "", 100, "a/1:live,a/2:tombstone,a/3:live,ab:live,b/1:live"},
		{"a/", "", 100, "a/1:live,a/2:tombstone,a/3:live"},
		{"a/", "a/1", 100, "a/2:tombstone,a/3:live"},
		{"a/", "", 2, "a/1:live,a/2:tombstone"},
		{"", "a/", 100, "a/1:live,a/2:tombstone,a/3:live,ab:live,b/1:live"},
		{"", "ab", 100, "b/1:live"},
		{"c", "", 100, ""},
	}
	for _, tc := range cases {
		got, err := s.Scan("b", tc.prefix, tc.after, tc.limit)
		if err != nil {
			t.Fatal(err)
		}
		if keys(got) != tc.want {
			t.Errorf("Scan(%q,%q,%d) = %s, expected %s", tc.prefix, tc.after, tc.limit, keys(got), tc.want)
		}
	}
	if got, _ := s.Scan("other", "", "", 10); len(got) != 0 {
		t.Errorf("unknown bucket should be empty: %v", got)
	}
}

// Concurrent overwrite and read: readers always get a complete version.
func TestConcurrentOverwriteAndRead(t *testing.T) {
	s := openStore(t, t.TempDir())
	versions := []string{strings.Repeat("a", 10000), strings.Repeat("b", 20000), strings.Repeat("c", 5000)}
	put(t, s, "b", "k", versions[0])

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, f, _, err := s.OpenObject("b", "k")
				if err != nil {
					t.Error(err)
					return
				}
				b, _ := io.ReadAll(f)
				f.Close()
				ok := false
				for _, v := range versions {
					ok = ok || bytes.Equal(b, []byte(v))
				}
				if !ok {
					t.Errorf("incomplete version read (%d bytes)", len(b))
					return
				}
			}
		}()
	}
	for i := 0; i < 100; i++ {
		st, err := s.Stage(strings.NewReader(versions[i%len(versions)]))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Commit("b", "k", st, Entry{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}
