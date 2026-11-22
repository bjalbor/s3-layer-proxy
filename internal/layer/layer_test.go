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

	e := put(t, s, "b", "a/../x", "eins")
	sum := md5.Sum([]byte("eins"))
	if e.State != Live || e.Size != 4 || e.ETag != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("unerwarteter Eintrag: %+v", e)
	}
	got, data, _ := read(t, s, "b", "a/../x")
	if data != "eins" || got.ContentType != "text/plain" {
		t.Fatalf("gelesen: %q %+v", data, got)
	}

	put(t, s, "b", "a/../x", "zwei, länger")
	_, data, _ = read(t, s, "b", "a/../x")
	if data != "zwei, länger" {
		t.Fatalf("nach Überschreiben: %q", data)
	}
	if n := countFiles(t, dir); n != 1 {
		t.Fatalf("alte Datei nicht entfernt: %d Dateien", n)
	}

	// Gleicher Key in anderem Bucket ist unabhängig
	if _, _, ok := read(t, s, "anderer", "a/../x"); ok {
		t.Fatal("Eintrag darf nur im eigenen Bucket existieren")
	}
}

func TestDeleteAndTombstone(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)

	put(t, s, "b", "k", "daten")
	if err := s.Delete("b", "k", true); err != nil {
		t.Fatal(err)
	}
	e, f, ok, err := s.OpenObject("b", "k")
	if err != nil || !ok || f != nil || e.State != Tombstone {
		t.Fatalf("Tombstone erwartet: %+v ok=%v f=%v err=%v", e, ok, f, err)
	}
	if n := countFiles(t, dir); n != 0 {
		t.Fatalf("Datei nach Tombstone nicht entfernt: %d", n)
	}

	// PUT hebt den Tombstone auf
	put(t, s, "b", "k", "neu")
	if _, data, _ := read(t, s, "b", "k"); data != "neu" {
		t.Fatalf("nach erneutem PUT: %q", data)
	}

	// Delete ohne Tombstone entfernt den Eintrag ganz
	if err := s.Delete("b", "k", false); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.Get("b", "k"); ok {
		t.Fatal("Eintrag sollte entfernt sein")
	}
	// Delete auf nicht existierendem Eintrag ist kein Fehler
	if err := s.Delete("b", "gibtsnicht", false); err != nil {
		t.Fatal(err)
	}
}

func TestStageReaderError(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	boom := errors.New("checksumme falsch")
	_, err := s.Stage(io.MultiReader(strings.NewReader("teil"), errReader{boom}))
	if !errors.Is(err, boom) {
		t.Fatalf("Fehler des Readers erwartet, bekommen %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "tmp"))
	if len(entries) != 0 {
		t.Fatalf("Temp-Datei nicht entfernt: %d", len(entries))
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestCommitCheckPreventsWrite(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	put(t, s, "b", "k", "alt")

	st, _ := s.Stage(strings.NewReader("neu"))
	defer st.Discard()
	denied := errors.New("precondition failed")
	_, err := s.Commit("b", "k", st, Entry{}, func(old *Entry) error {
		if old == nil || old.State != Live {
			t.Errorf("alter Eintrag fehlt: %+v", old)
		}
		return denied
	})
	if !errors.Is(err, denied) {
		t.Fatalf("Fehler aus check erwartet: %v", err)
	}
	if _, data, _ := read(t, s, "b", "k"); data != "alt" {
		t.Fatalf("Objekt wurde trotz check-Fehler ersetzt: %q", data)
	}
}

func TestRecover(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, "b", "bleibt", "daten")
	_ = s.Close()

	// Absturz simulieren: Temp-Datei und verwaiste Objektdatei
	_ = os.WriteFile(filepath.Join(dir, "tmp", "stage-123"), []byte("x"), 0o640)
	_ = os.MkdirAll(filepath.Join(dir, "objects", "ff"), 0o750)
	_ = os.WriteFile(filepath.Join(dir, "objects", "ff", "ffffffffffffffffffffffffffffffff"), []byte("x"), 0o640)

	s = openStore(t, dir)
	if entries, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(entries) != 0 {
		t.Errorf("tmp nicht geleert")
	}
	if n := countFiles(t, dir); n != 1 {
		t.Errorf("verwaiste Datei nicht entfernt: %d Dateien", n)
	}
	if _, data, _ := read(t, s, "b", "bleibt"); data != "daten" {
		t.Errorf("gültiges Objekt beschädigt: %q", data)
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
			t.Errorf("Scan(%q,%q,%d) = %s, erwartet %s", tc.prefix, tc.after, tc.limit, keys(got), tc.want)
		}
	}
	if got, _ := s.Scan("anderer", "", "", 10); len(got) != 0 {
		t.Errorf("unbekannter Bucket sollte leer sein: %v", got)
	}
}

// Paralleles Überschreiben und Lesen: Leser bekommen immer einen vollständigen Stand.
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
					t.Errorf("unvollständiger Stand gelesen (%d Bytes)", len(b))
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
