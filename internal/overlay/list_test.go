package overlay

import (
	"context"

	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/versity/versitygw/s3response"

	"s3-layer-proxy/internal/layer"
)

// listSource simuliert ListObjectsV2 einer S3-Quelle (Prefix, Delimiter,
// StartAfter, MaxKeys, ContinuationToken) über eine Key-Menge.
type listSource struct {
	fakeSource
	keys  []string
	calls int
}

func newListSource(keys []string) *listSource {
	ks := append([]string(nil), keys...)
	sort.Strings(ks)
	return &listSource{keys: ks}
}

func (f *listSource) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	f.calls++
	prefix, delim := aws.ToString(in.Prefix), aws.ToString(in.Delimiter)
	start := aws.ToString(in.StartAfter)
	if t := aws.ToString(in.ContinuationToken); t != "" {
		start = t
	}
	maxKeys := int32(1000)
	if in.MaxKeys != nil {
		maxKeys = *in.MaxKeys
	}
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	var count int32
	last := ""
	for _, k := range f.keys {
		if !strings.HasPrefix(k, prefix) || k <= start {
			continue
		}
		name, isPrefix := k, false
		if delim != "" {
			if i := strings.Index(k[len(prefix):], delim); i >= 0 {
				name, isPrefix = k[:len(prefix)+i+len(delim)], true
			}
		}
		if name == last || (isPrefix && name <= start) {
			continue
		}
		if count == maxKeys {
			out.IsTruncated = aws.Bool(true)
			out.NextContinuationToken = aws.String(last)
			break
		}
		if isPrefix {
			out.CommonPrefixes = append(out.CommonPrefixes, types.CommonPrefix{Prefix: aws.String(name)})
		} else {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k), Size: aws.Int64(1), ETag: aws.String(`"src"`)})
		}
		last = name
		count++
	}
	return out, nil
}

// listEntry ist ein Name im Listing; Prefixe enden mit "|P", lokale Objekte mit "|L".
func referenceListing(visible map[string]string, prefix, delim string) []string {
	var keys []string
	for k := range visible {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var out []string
	seen := map[string]bool{}
	for _, k := range keys {
		if delim != "" {
			if i := strings.Index(k[len(prefix):], delim); i >= 0 {
				g := k[:len(prefix)+i+len(delim)]
				if !seen[g] {
					seen[g] = true
					out = append(out, g+"|P")
				}
				continue
			}
		}
		out = append(out, k+"|"+visible[k])
	}
	return out
}

func newTestBackend(t *testing.T, src *listSource) (*Backend, *layer.Store) {
	t.Helper()
	store, err := layer.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	b := New(src, store, Options{})
	t.Cleanup(func() { close(b.stop); <-b.done })
	return b, store
}

func localPut(t *testing.T, s *layer.Store, key string) {
	t.Helper()
	st, err := s.Stage(strings.NewReader("lokal"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit("b", key, st, layer.Entry{ETag: `"lokal"`}, nil); err != nil {
		t.Fatal(err)
	}
}

// pageAllV2 holt alle Seiten über ContinuationToken und prüft Seitengrößen.
func pageAllV2(t *testing.T, b *Backend, prefix, delim string, maxKeys int32) []string {
	t.Helper()
	var out []string
	var token *string
	for page := 0; ; page++ {
		res, err := b.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
			Bucket: aws.String("b"), Prefix: aws.String(prefix), Delimiter: aws.String(delim),
			MaxKeys: aws.Int32(maxKeys), ContinuationToken: token})
		if err != nil {
			t.Fatal(err)
		}
		n := len(res.Contents) + len(res.CommonPrefixes)
		if int32(n) > maxKeys || aws.ToInt32(res.KeyCount) != int32(n) {
			t.Fatalf("Seite mit %d Einträgen (KeyCount %d) bei MaxKeys %d", n, aws.ToInt32(res.KeyCount), maxKeys)
		}
		if aws.ToBool(res.IsTruncated) && n == 0 {
			t.Fatal("leere Seite mit IsTruncated")
		}
		out = append(out, flatten(res.Contents, res.CommonPrefixes)...)
		if !aws.ToBool(res.IsTruncated) {
			return out
		}
		token = res.NextContinuationToken
		if page > 10000 {
			t.Fatal("Pagination endet nicht")
		}
	}
}

func pageAllV1(t *testing.T, b *Backend, prefix, delim string, maxKeys int32) []string {
	t.Helper()
	var out []string
	marker := ""
	for page := 0; ; page++ {
		res, err := b.ListObjects(context.Background(), &s3.ListObjectsInput{
			Bucket: aws.String("b"), Prefix: aws.String(prefix), Delimiter: aws.String(delim),
			MaxKeys: aws.Int32(maxKeys), Marker: aws.String(marker)})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, flatten(res.Contents, res.CommonPrefixes)...)
		if !aws.ToBool(res.IsTruncated) {
			return out
		}
		marker = aws.ToString(res.NextMarker)
		if page > 10000 {
			t.Fatal("Pagination endet nicht")
		}
	}
}

// flatten bringt Objekte und Prefixe einer Seite in die gemeinsame Sortierung.
func flatten(objs []s3response.Object, prefixes []types.CommonPrefix) []string {
	var out []string
	for _, o := range objs {
		origin := "S"
		if aws.ToString(o.ETag) == `"lokal"` {
			origin = "L"
		}
		out = append(out, aws.ToString(o.Key)+"|"+origin)
	}
	for _, p := range prefixes {
		out = append(out, aws.ToString(p.Prefix)+"|P")
	}
	sort.Slice(out, func(i, j int) bool { return strings.SplitN(out[i], "|", 2)[0] < strings.SplitN(out[j], "|", 2)[0] })
	return out
}

func TestListMergeBasics(t *testing.T) {
	src := newListSource([]string{"a/1", "a/2", "b/1", "b/2", "c", "d/x/1"})
	b, store := newTestBackend(t, src)
	localPut(t, store, "a/2")          // überschreibt Quellobjekt
	localPut(t, store, "a/3")          // neu
	localPut(t, store, "e/1")          // neue Gruppe nur lokal
	_ = store.Delete("b", "b/1", true) // Tombstones verdecken die ganze Gruppe b/
	_ = store.Delete("b", "b/2", true)
	_ = store.Delete("b", "c", true)

	got := pageAllV2(t, b, "", "", 1000)
	want := []string{"a/1|S", "a/2|L", "a/3|L", "d/x/1|S", "e/1|L"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ohne Delimiter:\n got %v\nwant %v", got, want)
	}
	got = pageAllV2(t, b, "", "/", 1000)
	want = []string{"a/|P", "d/|P", "e/|P"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mit Delimiter:\n got %v\nwant %v", got, want)
	}
	// Gruppe b/ teilweise verdeckt -> weiter sichtbar
	_ = store.Delete("b", "b/2", false)
	got = pageAllV2(t, b, "", "/", 1000)
	want = []string{"a/|P", "b/|P", "d/|P", "e/|P"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("teilweise verdeckte Gruppe:\n got %v\nwant %v", got, want)
	}
}

func TestListInvalidToken(t *testing.T) {
	b, _ := newTestBackend(t, newListSource(nil))
	_, err := b.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String("b"), ContinuationToken: aws.String("kaputt!")})
	if err == nil {
		t.Fatal("Fehler bei ungültigem Token erwartet")
	}
}

func TestListMaxKeysZero(t *testing.T) {
	b, _ := newTestBackend(t, newListSource([]string{"a"}))
	res, err := b.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String("b"), MaxKeys: aws.Int32(0)})
	if err != nil || len(res.Contents) != 0 || aws.ToBool(res.IsTruncated) {
		t.Fatalf("MaxKeys=0: %+v %v", res, err)
	}
}

// Zufällige Szenarien gegen eine Referenzimplementierung.
func TestListMergeRandomized(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	alphabet := []byte("ab/c.")
	randKey := func() string {
		n := 1 + rng.Intn(4)
		k := make([]byte, n)
		for i := range k {
			k[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(k)
	}

	for scenario := 0; scenario < 60; scenario++ {
		srcSet := map[string]bool{}
		for i := 0; i < rng.Intn(40); i++ {
			srcSet[randKey()] = true
		}
		var srcKeys []string
		for k := range srcSet {
			srcKeys = append(srcKeys, k)
		}
		src := newListSource(srcKeys)
		b, store := newTestBackend(t, src)

		// Sichtbarer Zustand: Key -> "S" (Quelle) oder "L" (Layer)
		visible := map[string]string{}
		for k := range srcSet {
			visible[k] = "S"
		}
		for i := 0; i < rng.Intn(30); i++ {
			k := randKey()
			switch rng.Intn(3) {
			case 0, 1:
				localPut(t, store, k)
				visible[k] = "L"
			case 2:
				// verhält sich wie DeleteObject: Tombstone, wenn in der Quelle
				if err := store.Delete("b", k, srcSet[k]); err != nil {
					t.Fatal(err)
				}
				delete(visible, k)
			}
		}

		for _, prefix := range []string{"", "a", "a/", "b/a", "/"} {
			for _, delim := range []string{"", "/", "a", "c."} {
				want := referenceListing(visible, prefix, delim)
				for _, mk := range []int32{1, 2, 3, 1000} {
					name := fmt.Sprintf("s%d p=%q d=%q mk=%d", scenario, prefix, delim, mk)
					if got := pageAllV2(t, b, prefix, delim, mk); !equalOrBothEmpty(got, want) {
						t.Fatalf("V2 %s:\n got %v\nwant %v", name, got, want)
					}
					if got := pageAllV1(t, b, prefix, delim, mk); !equalOrBothEmpty(got, want) {
						t.Fatalf("V1 %s:\n got %v\nwant %v", name, got, want)
					}
				}
			}
		}
	}
}

func equalOrBothEmpty(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}
