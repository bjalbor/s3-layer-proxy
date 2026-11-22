package layer

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func stage(t *testing.T, s *Store, data string) *Staged {
	t.Helper()
	st, err := s.Stage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestMultipartLifecycle(t *testing.T) {
	dir := t.TempDir()
	s := openStore(t, dir)
	now := time.Unix(1000, 0).UTC()

	u, err := s.CreateUpload("b", "k", Entry{ContentType: "text/plain"}, now)
	if err != nil {
		t.Fatal(err)
	}
	for nr, data := range map[int32]string{1: "eins-", 2: "zwei-", 3: "drei"} {
		if _, err := s.CommitPart(u.ID, nr, stage(t, s, data), Part{ETag: `"x"`}); err != nil {
			t.Fatal(err)
		}
	}
	// Part 2 ersetzen: alte Datei muss verschwinden
	if _, err := s.CommitPart(u.ID, 2, stage(t, s, "ZWEI-"), Part{ETag: `"y"`}); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(s.uploadDir(u.ID))
	if len(files) != 3 {
		t.Fatalf("erwartet 3 Part-Dateien, gefunden %d", len(files))
	}

	u, ok, err := s.GetUpload(u.ID)
	if err != nil || !ok || len(u.Parts) != 3 || u.Parts[2].ETag != `"y"` || u.Template.ContentType != "text/plain" {
		t.Fatalf("Upload falsch: %+v %v %v", u, ok, err)
	}

	var seen strings.Builder
	st, err := s.ConcatParts(u, []int32{1, 2, 3}, func(r io.Reader) io.Reader { return io.TeeReader(r, &seen) })
	if err != nil {
		t.Fatal(err)
	}
	if seen.String() != "eins-ZWEI-drei" || st.Size != 14 {
		t.Fatalf("Concat falsch: %q (%d)", seen.String(), st.Size)
	}
	if _, err := s.Commit("b", "k", st, Entry{ETag: `"mp-3"`, PartSizes: []int64{5, 5, 4}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUpload(u.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.uploadDir(u.ID)); !os.IsNotExist(err) {
		t.Fatal("Upload-Verzeichnis nicht entfernt")
	}
	e, data, _ := read(t, s, "b", "k")
	if data != "eins-ZWEI-drei" || len(e.PartSizes) != 3 {
		t.Fatalf("Objekt falsch: %q %+v", data, e)
	}

	if err := s.DeleteUpload(u.ID); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("ErrNoSuchUpload erwartet: %v", err)
	}
	if _, err := s.CommitPart(u.ID, 1, stage(t, s, "x"), Part{}); !errors.Is(err, ErrNoSuchUpload) {
		t.Fatalf("ErrNoSuchUpload erwartet: %v", err)
	}
}

func TestListAndCleanupUploads(t *testing.T) {
	s := openStore(t, t.TempDir())
	t0 := time.Unix(1000, 0).UTC()
	mk := func(bucket, key string, at time.Time) Upload {
		u, err := s.CreateUpload(bucket, key, Entry{}, at)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	mk("b", "z", t0)
	old := mk("b", "a", t0)
	mk("b", "a", t0.Add(time.Hour))
	mk("anderer", "a", t0)

	list, err := s.ListUploads("b")
	if err != nil || len(list) != 3 {
		t.Fatalf("ListUploads: %v %v", list, err)
	}
	if list[0].ID != old.ID || list[1].Key != "a" || list[2].Key != "z" {
		t.Fatalf("Sortierung falsch: %+v", list)
	}

	n, err := s.CleanupUploads(t0.Add(30 * time.Minute))
	if err != nil || n != 3 {
		t.Fatalf("Cleanup: n=%d err=%v", n, err)
	}
	list, _ = s.ListUploads("b")
	if len(list) != 1 || !list[0].Initiated.Equal(t0.Add(time.Hour)) {
		t.Fatalf("nach Cleanup: %+v", list)
	}
}

func TestRecoverUploads(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := s.CreateUpload("b", "k", Entry{}, time.Now())
	if _, err := s.CommitPart(u.ID, 1, stage(t, s, "teil"), Part{}); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()

	_ = os.WriteFile(filepath.Join(dir, "uploads", u.ID, "00002-verwaist"), []byte("x"), 0o640)
	_ = os.MkdirAll(filepath.Join(dir, "uploads", "unbekannt"), 0o750)

	s = openStore(t, dir)
	if _, err := os.Stat(filepath.Join(dir, "uploads", "unbekannt")); !os.IsNotExist(err) {
		t.Error("verwaistes Upload-Verzeichnis nicht entfernt")
	}
	files, _ := os.ReadDir(s.uploadDir(u.ID))
	if len(files) != 1 {
		t.Errorf("verwaiste Part-Datei nicht entfernt: %d Dateien", len(files))
	}
}
