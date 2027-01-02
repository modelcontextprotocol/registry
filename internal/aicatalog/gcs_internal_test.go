package aicatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
	"google.golang.org/api/storage/v1"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSharedCatalog(t *testing.T) {
	var object storage.Object
	var media []byte
	var downloads int
	serve := func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPost:
			require.Equal(t, strconv.FormatInt(object.Generation, 10), q.Get("ifGenerationMatch"))
			require.Equal(t, "multipart", q.Get("uploadType"))
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			require.NoError(t, err)
			parts := multipart.NewReader(r.Body, params["boundary"])
			meta, err := parts.NextPart()
			require.NoError(t, err)
			next := storage.Object{}
			require.NoError(t, json.NewDecoder(meta).Decode(&next))
			require.Equal(t, objectName, next.Name)
			require.Empty(t, next.ContentEncoding)
			payload, err := parts.NextPart()
			require.NoError(t, err)
			media, err = io.ReadAll(payload)
			require.NoError(t, err)
			require.Equal(t, checksum(media), next.Crc32c)
			next.Size = uint64(len(media))
			next.Generation = object.Generation + 1
			next.TimeCreated = time.Now().UTC().Format(time.RFC3339Nano)
			object = next
		case object.Generation == 0:
			w.WriteHeader(http.StatusNotFound)
			return w.Result(), nil
		case q.Get("alt") == "media":
			require.Equal(t, strconv.FormatInt(object.Generation, 10), q.Get("generation"))
			downloads++
			_, err := w.Write(media)
			return w.Result(), err
		}
		require.NoError(t, json.NewEncoder(w).Encode(object))
		return w.Result(), nil
	}
	client, err := storage.NewService(t.Context(), option.WithHTTPClient(&http.Client{Transport: roundTrip(serve)}))
	require.NoError(t, err)
	store := Store{client: client, bucket: "test-bucket"}
	source := func(_ context.Context, visit func(apiv0.ServerJSON) error) error {
		return visit(apiv0.ServerJSON{Name: "org.example/remote", Version: "1", Remotes: []model.Transport{{Type: "sse", URL: "https://example.org/sse"}}})
	}
	published, err := store.publish(t.Context(), source)
	require.NoError(t, err)
	first, err := store.load(t.Context(), nil)
	require.NoError(t, err)
	require.Equal(t, published.plain, first.plain)
	require.Equal(t, published.gzipped, first.gzipped)
	require.Equal(t, 1, first.entries)
	unchanged, err := store.load(t.Context(), first)
	require.NoError(t, err)
	require.Same(t, first, unchanged)
	require.Equal(t, 1, downloads)
	_, err = store.publish(t.Context(), func(context.Context, func(apiv0.ServerJSON) error) error { return errors.New("database offline") })
	require.Error(t, err)
	require.EqualValues(t, 1, object.Generation)
	_, err = store.publish(t.Context(), source)
	require.NoError(t, err)
	next, err := store.load(t.Context(), first)
	require.NoError(t, err)
	require.EqualValues(t, 2, next.generation)
	require.Equal(t, first.gzipped.etag, next.gzipped.etag)
	media[0] ^= 1
	_, err = store.load(t.Context(), first)
	require.ErrorContains(t, err, "checksum")
	object.TimeCreated = time.Now().Add(-2 * maxAge).Format(time.RFC3339)
	_, err = store.load(t.Context(), nil)
	require.ErrorContains(t, err, "expired")
	object.TimeCreated = time.Now().Format(time.RFC3339)
	object.Metadata["bytes"] = strconv.Itoa(maxSize + 1)
	_, err = store.load(t.Context(), first)
	require.ErrorContains(t, err, "metadata")
	require.Equal(t, 3, downloads)
}

func TestReadExact(t *testing.T) {
	for _, n := range []int{1, 2, 3} {
		got, err := readExact(bytes.NewReader([]byte("ok")), n)
		if n == 2 {
			require.NoError(t, err)
			require.Equal(t, "ok", string(got))
		} else {
			require.Error(t, err)
		}
	}
}

func TestCatalogMetricsAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := prometheus.NewRegistry()
		c := New(reg, "publisher")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		go c.run(ctx, refreshInterval, func(context.Context) (*snapshot, error) {
			if time.Now().After(start) {
				return nil, errors.New("upload failed")
			}
			return &snapshot{builtAt: start.Add(-44 * time.Minute), entries: 2, plain: encode([]byte("abc")), gzipped: encode([]byte("xx"))}, nil
		})
		synctest.Wait()
		require.True(t, c.Available())
		time.Sleep(refreshInterval)
		synctest.Wait()
		families, err := reg.Gather()
		require.NoError(t, err)
		values := map[string]float64{}
		for _, family := range families {
			m := family.Metric[0]
			require.Equal(t, "publisher", m.Label[0].GetValue())
			values[family.GetName()] = m.GetGauge().GetValue() + m.GetCounter().GetValue() + float64(m.GetHistogram().GetSampleCount())
		}
		require.Equal(t, 1., values["mcp_registry_ai_catalog_refresh_failures_total"])
		require.Equal(t, 2., values["mcp_registry_ai_catalog_refresh_duration_seconds"])
		require.Equal(t, 59.*60, values["mcp_registry_ai_catalog_snapshot_age_seconds"])
		require.Equal(t, 2., values["mcp_registry_ai_catalog_entries"])
		require.Equal(t, 3., values["mcp_registry_ai_catalog_snapshot_bytes"])
		require.Equal(t, 2., values["mcp_registry_ai_catalog_gzip_bytes"])
		time.Sleep(time.Minute)
		require.False(t, c.Available())
	})
}
