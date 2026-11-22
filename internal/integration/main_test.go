//go:build integration

// Integrationstests: SeaweedFS (testcontainers) als Quelle, Proxy im Testprozess.
// Aufruf: go test -tags integration ./internal/integration/...
//
// Nach allen Tests wird geprüft, dass die Quelle unverändert ist (Keys und
// SHA-256 aller Objekte) und kein schreibender Request am Guard ankam.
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
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"s3-layer-proxy/internal/config"
	"s3-layer-proxy/internal/server"
)

const (
	seaweedImage = "chrislusf/seaweedfs:4.54"
	srcAK        = "quelleadmin"
	srcSK        = "quellesecret"
	proxyAK      = "proxyaccess"
	proxySK      = "proxysecret"
	bucket       = "quelle"        // nur lesend über den Proxy genutzt
	wbucket      = "ueberlagerung" // für Schreibtests
)

var (
	sourceEndpoint string
	proxyEndpoint  string
	proxy          *server.Server
	srcAdmin       *s3.Client        // direkter Zugriff auf die Quelle (nur Befüllen/Prüfen)
	seeded         map[string][]byte // Inhalt von "quelle"
	wseeded        map[string][]byte // Inhalt von "ueberlagerung"
)

func newClient(endpoint, ak, sk string) *s3.Client {
	return s3.New(s3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(ak, sk, ""),
	})
}

// proxyClient liefert einen Client gegen den Proxy mit gültigen Zugangsdaten.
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
		log.Printf("SeaweedFS-Start fehlgeschlagen: %v", err)
		return 1
	}
	defer func() { _ = c.Terminate(ctx) }()

	host, _ := c.Host(ctx)
	port, _ := c.MappedPort(ctx, "8333/tcp")
	sourceEndpoint = fmt.Sprintf("http://%s:%s", host, port.Port())
	srcAdmin = newClient(sourceEndpoint, srcAK, srcSK)

	if err := seed(ctx); err != nil {
		log.Printf("Befüllen der Quelle fehlgeschlagen: %v", err)
		return 1
	}
	before, err := snapshotSource(ctx)
	if err != nil {
		log.Printf("Snapshot der Quelle fehlgeschlagen: %v", err)
		return 1
	}

	stop, err := startProxy()
	if err != nil {
		log.Printf("Proxy-Start fehlgeschlagen: %v", err)
		return 1
	}
	code := m.Run()
	stop()

	// Grundregel: Die Quelle wurde nicht verändert.
	after, err := snapshotSource(ctx)
	if err != nil {
		log.Printf("Snapshot der Quelle nach den Tests fehlgeschlagen: %v", err)
		return 1
	}
	if diff := compareSnapshots(before, after); diff != "" {
		log.Printf("FEHLER: Quelle wurde verändert:\n%s", diff)
		code = 1
	} else {
		log.Printf("Quelle unverändert (%d Objekte geprüft)", len(after))
	}
	if n := proxy.Guard.Blocked(); n != 0 {
		log.Printf("FEHLER: %d schreibende Requests an die Quelle wurden blockiert", n)
		code = 1
	} else {
		log.Printf("Guard: %d lesende, 0 schreibende Requests an die Quelle", proxy.Guard.Allowed())
	}
	return code
}

// seed legt die Buckets an und befüllt sie direkt (nicht über den Proxy) mit
// zufälligen Testdaten in einer festen Key-Struktur. "quelle" wird über den
// Proxy nur gelesen, "ueberlagerung" für die Schreibtests genutzt.
func seed(ctx context.Context) error {
	var err error
	for i := 0; i < 30; i++ { // SeaweedFS braucht nach dem Port-Öffnen noch etwas
		if _, err = srcAdmin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		return fmt.Errorf("bucket anlegen: %w", err)
	}
	if seeded, err = seedBucket(ctx, bucket); err != nil {
		return err
	}
	if _, err = srcAdmin.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(wbucket)}); err != nil {
		return fmt.Errorf("bucket anlegen: %w", err)
	}
	wseeded, err = seedBucket(ctx, wbucket)
	return err
}

func seedBucket(ctx context.Context, bucket string) (map[string][]byte, error) {
	seeded := map[string][]byte{}
	keys := []string{"root.txt", "z-last.bin", "leer.bin"}
	for _, dir := range []string{"a", "b", "c/sub"} {
		for i := 0; i < 5; i++ {
			keys = append(keys, fmt.Sprintf("%s/datei-%02d.bin", dir, i))
		}
	}
	keys = append(keys, "sonder/ä ö ü+&=?.txt")
	for _, k := range keys {
		size := 1024 + int(randBytes(1)[0])*97
		if k == "leer.bin" {
			size = 0
		}
		seeded[k] = randBytes(size)
	}
	seeded["gross/12mib.bin"] = randBytes(12 << 20)

	for k, data := range seeded {
		in := &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(k), Body: bytes.NewReader(data)}
		if k == "root.txt" {
			in.ContentType = aws.String("text/plain")
			in.Metadata = map[string]string{"herkunft": "quelle"}
		}
		if _, err := srcAdmin.PutObject(ctx, in); err != nil {
			return nil, fmt.Errorf("put %s/%s: %w", bucket, k, err)
		}
	}
	return seeded, nil
}

// snapshotSource liefert Key -> SHA-256 aller Objekte aller Buckets der Quelle.
func snapshotSource(ctx context.Context) (map[string]string, error) {
	snap := map[string]string{}
	bl, err := srcAdmin.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil {
		return nil, err
	}
	for _, b := range bl.Buckets {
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
			diffs = append(diffs, "fehlt: "+k)
		} else if v != w {
			diffs = append(diffs, "geändert: "+k)
		}
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			diffs = append(diffs, "neu: "+k)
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

func startProxy() (func(), error) {
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	dataDir, err := os.MkdirTemp("", "s3lp-data-")
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(func(k string) string {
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
	proxy, err = server.New(cfg)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- proxy.Run(ctx) }()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			cancel()
			return nil, fmt.Errorf("proxy beendet: %w", err)
		default:
		}
		resp, err := http.Get(proxyEndpoint + server.HealthPath)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return func() {
					cancel()
					<-done
					_ = os.RemoveAll(dataDir)
				}, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	cancel()
	return nil, fmt.Errorf("proxy nicht rechtzeitig bereit")
}
