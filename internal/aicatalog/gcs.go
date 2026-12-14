package aicatalog

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"strconv"
	"time"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/storage/v1"
)

const objectName = "ai-catalog.json.gz"

// Store uses a single object. GCS publishes the compressed payload and its
// metadata together. Readers pin the generation they inspected.
type Store struct {
	client *storage.Service
	bucket string
}

func NewStore(ctx context.Context, bucket string) (*Store, error) {
	if bucket == "" {
		return nil, errors.New("AI Catalog requires a bucket")
	}
	client, err := storage.NewService(ctx, option.WithScopes(storage.DevstorageReadWriteScope))
	if err != nil {
		return nil, err
	}
	return &Store{client: client, bucket: bucket}, nil
}

// Publish runs on the single scheduled publisher, never on a serving replica.
func (c *Catalog) Publish(ctx context.Context, store *Store, list Source) {
	c.run(ctx, refreshInterval, func(ctx context.Context) (*snapshot, error) {
		return store.publish(ctx, list)
	})
}

// Subscribe never calls the database, including on cold start or GCS failure.
func (c *Catalog) Subscribe(ctx context.Context, store *Store) {
	c.run(ctx, 30*time.Second, func(ctx context.Context) (*snapshot, error) {
		return store.load(ctx, c.current.Load())
	})
}

func checksum(data []byte) string {
	sum := crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli))
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, sum))
}

func (g *Store) publish(ctx context.Context, list Source) (*snapshot, error) {
	// Compare against the generation from before the query, so a delayed
	// previous publisher cannot overwrite a more recent successful build.
	var generation int64
	old, err := g.client.Objects.Get(g.bucket, objectName).Fields("generation").Context(ctx).Do()
	if err == nil {
		generation = old.Generation
	} else {
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) || apiErr.Code != http.StatusNotFound {
			return nil, fmt.Errorf("lookup catalog: %w", err)
		}
	}
	s, err := build(ctx, list)
	if err != nil {
		return nil, err
	}
	// Store as opaque gzip, without Content-Encoding. The gateway-facing
	// handler negotiates the representation and computes its own ETag.
	obj := &storage.Object{
		Name: objectName, ContentType: "application/gzip", CacheControl: "private, no-store",
		Crc32c: checksum(s.gzipped.body),
		Metadata: map[string]string{
			"entries": strconv.Itoa(s.entries),
			"bytes":   strconv.Itoa(len(s.plain.body)),
		},
	}
	written, err := g.client.Objects.Insert(g.bucket, obj).IfGenerationMatch(generation).
		Media(bytes.NewReader(s.gzipped.body), googleapi.ContentType(obj.ContentType), googleapi.ChunkSize(0)).
		Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("publish catalog: %w", err)
	}
	s.generation = written.Generation
	return s, nil
}

func (g *Store) load(ctx context.Context, current *snapshot) (*snapshot, error) {
	obj, err := g.client.Objects.Get(g.bucket, objectName).Context(ctx).Do()
	if err != nil {
		return nil, fmt.Errorf("lookup catalog: %w", err)
	}
	if current != nil && obj.Generation == current.generation {
		return current, nil // Polling an unchanged object must never reset its age.
	}
	return g.download(ctx, obj)
}

func (g *Store) download(ctx context.Context, obj *storage.Object) (*snapshot, error) {
	created, err := time.Parse(time.RFC3339Nano, obj.TimeCreated)
	if err != nil || time.Since(created) >= maxAge || time.Until(created) > time.Minute {
		return nil, errors.New("expired or invalid catalog creation time")
	}
	entries, err := strconv.Atoi(obj.Metadata["entries"])
	if err != nil || entries < 0 {
		return nil, errors.New("invalid catalog entry count")
	}
	size, err := strconv.Atoi(obj.Metadata["bytes"])
	if err != nil || size < 1 || size > maxSize || obj.Size == 0 || obj.Size > maxSize+(1<<20) || obj.Generation <= 0 {
		return nil, errors.New("invalid catalog object metadata")
	}
	resp, err := g.client.Objects.Get(g.bucket, objectName).Generation(obj.Generation).Context(ctx).Download()
	if err != nil {
		return nil, fmt.Errorf("download catalog: %w", err)
	}
	defer resp.Body.Close()
	compressed, err := readExact(resp.Body, int(obj.Size))
	if err != nil {
		return nil, err
	}
	if checksum(compressed) != obj.Crc32c {
		return nil, errors.New("catalog checksum mismatch")
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	body, err := readExact(reader, size)
	if err != nil {
		return nil, err
	}
	if !json.Valid(body) || !bytes.HasPrefix(body, []byte(`{"specVersion":"0.9","entries":[`)) {
		return nil, errors.New("invalid catalog document")
	}
	return &snapshot{builtAt: created, entries: entries, generation: obj.Generation, plain: encode(body), gzipped: encode(compressed)}, nil
}

// Read through EOF for gzip integrity checks, without unbounded expansion.
func readExact(r io.Reader, size int) ([]byte, error) {
	buf := make([]byte, size+1)
	n, err := io.ReadFull(r, buf)
	if n != size || !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("catalog payload length or integrity error (expected %d, received %d)", size, n)
	}
	return buf[:size], nil
}
