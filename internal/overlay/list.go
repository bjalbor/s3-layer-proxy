package overlay

import (
	"context"
	"encoding/base64"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"s3-layer-proxy/internal/layer"
)

// Listing-Merge
//
// Zwei sortierte Ströme werden zusammengeführt: die Quelle (ListObjectsV2 mit
// Prefix/Delimiter, seitenweise) und der Layer (Scan, lokal nach Delimiter
// gruppiert). Bei gleichem Namen gewinnt der Layer: live → lokales Objekt,
// Tombstone → ausgeblendet. Ein CommonPrefix der Quelle, unter dem der Layer
// nur Tombstones hat, wird per Zusatz-Listing geprüft (sourceGroupVisible).
//
// Pagination: Der zuletzt gelieferte Name (Key oder CommonPrefix) ist die
// Untergrenze ("bound") der nächsten Seite. Bei der Quelle wird er als
// StartAfter übergeben; Einträge mit Name <= bound werden auf beiden Seiten
// verworfen. Das funktioniert auch nach einem CommonPrefix, weil dessen Name
// kleiner ist als jeder Key darunter und eine erneut gelieferte Gruppe
// verworfen wird.

const (
	maxListKeys    = 1000
	localBatchSize = 1000
	tokenPrefix    = "s3lp1:"
)

type listParams struct {
	bucket, prefix, delimiter, bound string
	maxKeys                          int32
}

type listResult struct {
	objects   []s3response.Object
	prefixes  []types.CommonPrefix
	truncated bool
	last      string
}

func (b *Backend) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input) (s3response.ListObjectsV2Result, error) {
	bound := aws.ToString(in.StartAfter)
	if tok := aws.ToString(in.ContinuationToken); tok != "" {
		var err error
		if bound, err = decodeToken(tok); err != nil {
			return s3response.ListObjectsV2Result{}, err
		}
	}
	p := listParams{bucket: aws.ToString(in.Bucket), prefix: aws.ToString(in.Prefix),
		delimiter: aws.ToString(in.Delimiter), bound: bound, maxKeys: clampMaxKeys(in.MaxKeys)}
	r, err := b.list(ctx, p)
	if err != nil {
		return s3response.ListObjectsV2Result{}, err
	}
	count := int32(len(r.objects) + len(r.prefixes))
	res := s3response.ListObjectsV2Result{
		Name:              in.Bucket,
		Prefix:            in.Prefix,
		Delimiter:         in.Delimiter,
		StartAfter:        in.StartAfter,
		ContinuationToken: nonEmpty(in.ContinuationToken),
		MaxKeys:           &p.maxKeys,
		KeyCount:          &count,
		IsTruncated:       aws.Bool(r.truncated),
		Contents:          r.objects,
		CommonPrefixes:    r.prefixes,
	}
	if r.truncated {
		res.NextContinuationToken = aws.String(encodeToken(r.last))
	}
	return res, nil
}

func (b *Backend) ListObjects(ctx context.Context, in *s3.ListObjectsInput) (s3response.ListObjectsResult, error) {
	p := listParams{bucket: aws.ToString(in.Bucket), prefix: aws.ToString(in.Prefix),
		delimiter: aws.ToString(in.Delimiter), bound: aws.ToString(in.Marker), maxKeys: clampMaxKeys(in.MaxKeys)}
	r, err := b.list(ctx, p)
	if err != nil {
		return s3response.ListObjectsResult{}, err
	}
	res := s3response.ListObjectsResult{
		Name:           in.Bucket,
		Prefix:         in.Prefix,
		Marker:         in.Marker,
		Delimiter:      in.Delimiter,
		MaxKeys:        &p.maxKeys,
		IsTruncated:    aws.Bool(r.truncated),
		Contents:       r.objects,
		CommonPrefixes: r.prefixes,
	}
	if r.truncated {
		res.NextMarker = aws.String(r.last)
	}
	return res, nil
}

func clampMaxKeys(m *int32) int32 {
	if m == nil || *m > maxListKeys {
		return maxListKeys
	}
	if *m < 0 {
		return 0
	}
	return *m
}

func encodeToken(last string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(tokenPrefix + last))
}

func decodeToken(tok string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil || !strings.HasPrefix(string(raw), tokenPrefix) {
		return "", s3err.GetAPIError(s3err.ErrInvalidToken)
	}
	return strings.TrimPrefix(string(raw), tokenPrefix), nil
}

// list führt den Merge für eine Seite aus.
func (b *Backend) list(ctx context.Context, p listParams) (listResult, error) {
	var r listResult
	if p.maxKeys == 0 {
		return r, nil
	}
	src := &sourceIter{ctx: ctx, b: b, p: p, pageSize: min(maxListKeys, p.maxKeys+16)}
	loc := &localIter{store: b.store, p: p}

	for {
		s, err := src.peek()
		if err != nil {
			return r, err
		}
		l, err := loc.peek()
		if err != nil {
			return r, err
		}
		if s == nil && l == nil {
			return r, nil
		}

		var emit *listItem
		switch {
		case s != nil && (l == nil || s.name < l.name):
			src.next()
			emit = s
		case l != nil && (s == nil || l.name < s.name):
			loc.next()
			if l.prefix && l.liveAny || !l.prefix && l.entry.State == layer.Live {
				emit = l
			}
		default: // gleicher Name
			src.next()
			loc.next()
			switch {
			case l.prefix && l.liveAny:
				emit = l
			case l.prefix:
				// Nur Tombstones unter dieser Gruppe: sichtbar, wenn die Quelle
				// mindestens einen nicht verdeckten Key darunter hat.
				if l.name <= p.bound {
					continue
				}
				ok, err := b.sourceGroupVisible(ctx, p.bucket, l.name)
				if err != nil {
					return r, err
				}
				if ok {
					emit = s
				}
			case l.entry.State == layer.Live:
				emit = l
			}
		}
		if emit == nil || emit.name <= p.bound {
			continue
		}
		if int32(len(r.objects)+len(r.prefixes)) == p.maxKeys {
			r.truncated = true
			return r, nil
		}
		if emit.prefix {
			r.prefixes = append(r.prefixes, types.CommonPrefix{Prefix: aws.String(emit.name)})
		} else {
			r.objects = append(r.objects, emit.object())
		}
		r.last = emit.name
	}
}

// sourceGroupVisible prüft, ob die Quelle unter prefix mindestens einen Key
// hat, der im Layer nicht durch einen Tombstone verdeckt ist.
func (b *Backend) sourceGroupVisible(ctx context.Context, bucket, prefix string) (bool, error) {
	var token *string
	for {
		out, err := b.src.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket), Prefix: aws.String(prefix), ContinuationToken: token})
		if err != nil {
			return false, err
		}
		for _, o := range out.Contents {
			e, ok, err := b.store.Get(bucket, aws.ToString(o.Key))
			if err != nil {
				return false, err
			}
			if !ok || e.State == layer.Live {
				return true, nil
			}
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			return false, nil
		}
		token = out.NextContinuationToken
	}
}

// listItem ist ein Eintrag aus Quelle oder Layer.
type listItem struct {
	name   string
	prefix bool

	src   *types.Object // Objekt aus der Quelle
	entry layer.Entry   // Objekt aus dem Layer (src == nil, !prefix)

	liveAny bool // Gruppe im Layer: mindestens ein Live-Eintrag
}

func (it *listItem) object() s3response.Object {
	if it.src != nil {
		return convertObjects([]types.Object{*it.src})[0]
	}
	e := it.entry
	size, modified := e.Size, e.Modified
	o := s3response.Object{Key: aws.String(it.name), ETag: aws.String(e.ETag), Size: &size,
		LastModified: &modified, StorageClass: types.ObjectStorageClassStandard,
		ChecksumType: types.ChecksumType(e.ChecksumType)}
	if e.ChecksumAlgorithm != "" {
		o.ChecksumAlgorithm = []types.ChecksumAlgorithm{types.ChecksumAlgorithm(e.ChecksumAlgorithm)}
	}
	return o
}

// sourceIter liefert die Einträge der Quelle (Keys und CommonPrefixes) sortiert.
type sourceIter struct {
	ctx      context.Context
	b        *Backend
	p        listParams
	pageSize int32

	buf     []*listItem
	token   *string
	started bool
	done    bool
}

func (it *sourceIter) peek() (*listItem, error) {
	for len(it.buf) == 0 && !it.done {
		if err := it.fetch(); err != nil {
			return nil, err
		}
	}
	if len(it.buf) == 0 {
		return nil, nil
	}
	return it.buf[0], nil
}

func (it *sourceIter) next() { it.buf = it.buf[1:] }

func (it *sourceIter) fetch() error {
	in := &s3.ListObjectsV2Input{
		Bucket:    aws.String(it.p.bucket),
		Prefix:    nonEmpty(aws.String(it.p.prefix)),
		Delimiter: nonEmpty(aws.String(it.p.delimiter)),
		MaxKeys:   aws.Int32(it.pageSize),
	}
	if it.started {
		in.ContinuationToken = it.token
	} else {
		in.StartAfter = nonEmpty(aws.String(it.p.bound))
	}
	it.started = true
	out, err := it.b.src.ListObjectsV2(it.ctx, in)
	if err != nil {
		return err
	}
	for i := range out.Contents {
		it.buf = append(it.buf, &listItem{name: aws.ToString(out.Contents[i].Key), src: &out.Contents[i]})
	}
	for _, cp := range out.CommonPrefixes {
		it.buf = append(it.buf, &listItem{name: aws.ToString(cp.Prefix), prefix: true})
	}
	sort.Slice(it.buf, func(i, j int) bool { return it.buf[i].name < it.buf[j].name })
	if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
		it.done = true
	}
	it.token = out.NextContinuationToken
	return nil
}

// localIter liefert die Einträge des Layers sortiert und – bei gesetztem
// Delimiter – zu Gruppen zusammengefasst.
type localIter struct {
	store *layer.Store
	p     listParams

	raw     []layer.KeyEntry
	after   string // letzter gescannter Key
	started bool
	done    bool
	head    *listItem
}

func (it *localIter) peekRaw() (*layer.KeyEntry, error) {
	if len(it.raw) == 0 && !it.done {
		after := it.after
		if !it.started {
			after = it.p.bound
			it.started = true
		}
		batch, err := it.store.Scan(it.p.bucket, it.p.prefix, after, localBatchSize)
		if err != nil {
			return nil, err
		}
		if len(batch) < localBatchSize {
			it.done = true
		}
		if len(batch) > 0 {
			it.after = batch[len(batch)-1].Key
		}
		it.raw = batch
	}
	if len(it.raw) == 0 {
		return nil, nil
	}
	return &it.raw[0], nil
}

func (it *localIter) peek() (*listItem, error) {
	if it.head != nil {
		return it.head, nil
	}
	ke, err := it.peekRaw()
	if err != nil || ke == nil {
		return nil, err
	}
	if d := it.p.delimiter; d != "" {
		if i := strings.Index(ke.Key[len(it.p.prefix):], d); i >= 0 {
			group := ke.Key[:len(it.p.prefix)+i+len(d)]
			item := &listItem{name: group, prefix: true}
			for ke != nil && strings.HasPrefix(ke.Key, group) {
				item.liveAny = item.liveAny || ke.Entry.State == layer.Live
				it.raw = it.raw[1:]
				if ke, err = it.peekRaw(); err != nil {
					return nil, err
				}
			}
			it.head = item
			return item, nil
		}
	}
	it.raw = it.raw[1:]
	it.head = &listItem{name: ke.Key, entry: ke.Entry}
	return it.head, nil
}

func (it *localIter) next() { it.head = nil }
