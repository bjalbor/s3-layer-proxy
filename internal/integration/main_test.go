//go:build integration

// Integration tests: SeaweedFS (testcontainers) as source, proxy inside the test process.
// Run: go test -tags integration ./internal/integration/...
//
// After all tests it is verified that the source is unchanged (keys and
// SHA-256 of all objects) and that no write request reached the guard.
package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/bjalbor/s3-layer-proxy/internal/config"
	"github.com/bjalbor/s3-layer-proxy/internal/server"
)

const (
	seaweedImage = "chrislusf/seaweedfs:4.54"
	srcAK        = "sourceadmin"
	srcSK        = "sourcesecret"
	proxyAK      = "proxyaccess"
	proxySK      = "proxysecret"
	bucket       = "source"  // only read through the proxy
	wbucket      = "overlay" // for write tests
	mbucket      = "merge"   // listing merge through the proxy
	oraclePrefix = "expected-"
	oracleBucket = oraclePrefix + mbucket // reference: same operations applied directly in SeaweedFS
)

var (
	sourceEndpoint string
	proxyEndpoint  string
	proxy          *server.Server
	srcAdmin       *s3.Client        // direct access to the source (seeding/verification only)
	seeded         map[string][]byte // content of "source"
	wseeded        map[string][]byte // content of "overlay"
)

func newClient(endpoint, ak, sk string) *s3.Client {
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(ak, sk, ""),
	})
}

// proxyClient returns a client for the proxy with valid credentials.
func proxyClient() *s3.Client { return newClient(proxyEndpoint, proxyAK, proxySK) }

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx := context.Background()

	cfgFile, _ := filepath.Abs("../../dev/seaweedfs-s3.json")
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        seaweedImage,
			Cmd:          []string{"server", "-dir=/data", "-s3", "-s3.config=/etc/seaweedfs/s3.json"},
			ExposedPorts: []string{"8333/tcp"},
			Files:        []testcontainers.ContainerFile{{HostFilePath: cfgFile, ContainerFilePath: "/etc/seaweedfs/s3.json", FileMode: 0o644}},
			WaitingFor:   wait.ForListeningPort("8333/tcp").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		log.Printf("starting SeaweedFS failed: %v", err)
		return 1
	}
	defer func() { _ = c.Terminate(ctx) }()

	host, _ := c.Host(ctx)
	port, _ := c.MappedPort(ctx, "8333/tcp")
	sourceEndpoint = fmt.Sprintf("http://%s:%s", host, port.Port())
	srcAdmin = newClient(sourceEndpoint, srcAK, srcSK)

	if err := seed(ctx); err != nil {
		log.Printf("seeding the source failed: %v", err)
		return 1
	}
	before, err := snapshotSource(ctx)
	if err != nil {
		log.Printf("snapshot of the source failed: %v", err)
		return 1
	}

	stop, err := startProxy()
	if err != nil {
		log.Printf("starting the proxy failed: %v", err)
		return 1
	}
	code := m.Run()
	stop()

	// Ground rule: the source has not been modified.
	after, err := snapshotSource(ctx)
	if err != nil {
		log.Printf("snapshot of the source after the tests failed: %v", err)
		return 1
	}
	if diff := compareSnapshots(before, after); diff != "" {
		log.Printf("ERROR: source was modified:\n%s", diff)
		code = 1
	} else {
		log.Printf("source unchanged (%d objects checked)", len(after))
	}
	if blockedSum != 0 {
		log.Printf("ERROR: %d write requests to the source were blocked", blockedSum)
		code = 1
	} else {
		log.Printf("guard: %d read, 0 write requests to the source", allowedSum)
	}
	return code
}

// seed creates the buckets and fills them directly (not through the proxy) with
// random test data in a fixed key layout. "source" is only read through the
// proxy, "overlay" is used for the write tests.
func seed(ctx context.Context) error {
	var err error
	for i := 0; i < 30; i++ { // SeaweedFS needs a moment after opening the port
		if _, err = srcAdmin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return fmt.Errorf("create bucket: %w", err)
	}
	if seeded, err = seedBucket(ctx, bucket, nil); err != nil {
		return err
	}
	if wseeded, err = seedBucket(ctx, wbucket, nil); err != nil {
		return err
	}
	// merge bucket and expected bucket with identical content (see list_test.go).
	mseeded, err := seedBucket(ctx, mbucket, nil)
	if err != nil {
		return err
	}
	_, err = seedBucket(ctx, oracleBucket, mseeded)
	return err
}

// seedBucket creates bucket (if needed) and fills it. With data == nil
// random test data is generated, otherwise data is written.
func seedBucket(ctx context.Context, bucket string, data map[string][]byte) (map[string][]byte, error) {
	if _, err := srcAdmin.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(bucket)}); err != nil {
		if _, err := srcAdmin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
			return nil, fmt.Errorf("create bucket %s: %w", bucket, err)
		}
	}
	if data != nil {
		return data, putAll(ctx, bucket, data)
	}
	seeded := map[string][]byte{}
	keys := []string{"root.txt", "z-last.bin", "empty.bin"}
	for _, dir := range []string{"a", "b", "c/sub"} {
		for i := 0; i < 5; i++ {
			keys = append(keys, fmt.Sprintf("%s/file-%02d.bin", dir, i))
		}
	}
	keys = append(keys, "special/ä ö ü+&=?.txt")
	for _, k := range keys {
		size := 1024 + int(randBytes(1)[0])*97
		if k == "empty.bin" {
			size = 0
		}
		seeded[k] = randBytes(size)
	}
	seeded["large/12mib.bin"] = randBytes(12 << 20)
	return seeded, putAll(ctx, bucket, seeded)
}

func putAll(ctx context.Context, bucket string, objects map[string][]byte) error {
	for k, data := range objects {
		in := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(k), Body: bytes.NewReader(data)}
		if k == "root.txt" {
			in.ContentType = aws.String("text/plain")
			in.Metadata = map[string]string{"origin": "source"}
		}
		if _, err := srcAdmin.PutObject(ctx, in); err != nil {
			return fmt.Errorf("put %s/%s: %w", bucket, k, err)
		}
	}
	return nil
}

// snapshotSource returns key -> SHA-256 for all objects in all buckets of the source.
func snapshotSource(ctx context.Context) (map[string]string, error) {
	snap := map[string]string{}
	bl, err := srcAdmin.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		return nil, err
	}
	for _, b := range bl.Buckets {
		// expected buckets are modified by the tests directly in the source; the proxy
		// never accesses them (write attempts by the proxy are also caught by the guard).
		if strings.HasPrefix(aws.ToString(b.Name), oraclePrefix) {
			continue
		}
		p := s3.NewListObjectsV2Paginator(srcAdmin, &s3.ListObjectsV2Input{Bucket: b.Name})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, o := range page.Contents {
				out, err := srcAdmin.GetObject(ctx, &s3.GetObjectInput{Bucket: b.Name, Key: o.Key})
				if err != nil {
					return nil, err
				}
				h := sha256.New()
				_, err = io.Copy(h, out.Body)
				out.Body.Close()
				if err != nil {
					return nil, err
				}
				snap[*b.Name+"/"+*o.Key] = fmt.Sprintf("%x", h.Sum(nil))
			}
		}
	}
	return snap, nil
}

func compareSnapshots(before, after map[string]string) string {
	var diffs []string
	for k, v := range before {
		if w, ok := after[k]; !ok {
			diffs = append(diffs, "missing: "+k)
		} else if v != w {
			diffs = append(diffs, "changed: "+k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			diffs = append(diffs, "new: "+k)
		}
	}
	sort.Strings(diffs)
	out := ""
	for _, d := range diffs {
		out += "  " + d + "\n"
	}
	return out
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// Running proxy inside the test process; restartProxy restarts it with the same
// port and data directory (embedgw allows only one instance at a time).
var (
	proxyCfg    config.Config
	proxyCancel context.CancelFunc
	proxyDone   chan error
	blockedSum  int64 // blocked requests of earlier instances
	allowedSum  int64
)

func startProxy() (func(), error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	dataDir, err := os.MkdirTemp("", "s3lp-data-")
	if err != nil {
		return nil, err
	}
	proxyCfg, err = config.Load(func(k string) string {
		return map[string]string{
			"S3LP_LISTEN":            fmt.Sprintf("127.0.0.1:%d", port),
			"S3LP_ACCESS_KEY":        proxyAK,
			"S3LP_SECRET_KEY":        proxySK,
			"S3LP_DATA_DIR":          dataDir,
			"S3LP_SOURCE_ENDPOINT":   sourceEndpoint,
			"S3LP_SOURCE_ACCESS_KEY": srcAK,
			"S3LP_SOURCE_SECRET_KEY": srcSK,
		}[k]
	})
	if err != nil {
		return nil, err
	}
	proxyEndpoint = fmt.Sprintf("http://127.0.0.1:%d", port)
	if err := runProxy(); err != nil {
		return nil, err
	}
	return func() {
		stopProxy()
		_ = os.RemoveAll(dataDir)
	}, nil
}

func runProxy() error {
	var err error
	proxy, err = server.New(proxyCfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- proxy.Run(ctx) }()
	proxyCancel, proxyDone = cancel, done

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			cancel()
			return fmt.Errorf("proxy exited: %w", err)
		default:
		}
		resp, err := http.Get(proxyEndpoint + server.HealthPath)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	return fmt.Errorf("proxy not ready in time")
}

func stopProxy() {
	proxyCancel()
	<-proxyDone
	blockedSum += proxy.Guard.Blocked()
	allowedSum += proxy.Guard.Allowed()
}

// restartProxy stops the proxy and starts it again with the same data directory.
func restartProxy() error {
	stopProxy()
	return runProxy()
}
