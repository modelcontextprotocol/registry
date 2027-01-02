package aicatalog_test

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/modelcontextprotocol/registry/internal/aicatalog"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func request(c *aicatalog.Catalog, encoding, etag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/.well-known/ai-catalog.json", nil)
	r.Header.Set("Accept-Encoding", encoding)
	r.Header.Set("If-None-Match", etag)
	w := httptest.NewRecorder()
	c.ServeHTTP(w, r)
	return w
}

func TestCatalog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c aicatalog.Catalog
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		server := apiv0.ServerJSON{
			Name: "org.example/demo", Version: "2", Description: "Demo", Title: "Demo server",
			Repository: &model.Repository{URL: "https://example.org"},
			Packages:   []model.Package{{RegistryType: "npm"}}, Meta: &apiv0.ServerMeta{},
			Remotes: []model.Transport{
				{Type: "sse", URL: "https://example.org/sse"},
				{Type: "streamable-http", URL: "https://example.org/{region}",
					Variables: map[string]model.Input{"region": {Default: "eu"}},
					Headers:   []model.KeyValueInput{{Name: "X-Key"}}},
			},
		}
		go c.Run(ctx, func(_ context.Context, visit func(apiv0.ServerJSON) error) error {
			return visit(server)
		})
		synctest.Wait()
		plain := request(&c, "gzip;q=0", "")
		require.Equal(t, http.StatusOK, plain.Code)
		require.Equal(t, "application/ai-catalog+json", plain.Header().Get("Content-Type"))
		require.Empty(t, plain.Header().Get("Content-Encoding"))
		require.Equal(t, "Accept-Encoding", plain.Header().Get("Vary"))
		require.Contains(t, plain.Header().Get("Cache-Control"), "max-age=60")
		require.JSONEq(t, `{"specVersion":"0.9","entries":[{
			"identifier":"org.example/demo","version":"2","type":"application/mcp-server-card+json",
			"data":{
				"$schema":"https://static.modelcontextprotocol.io/schemas/v1/server-card.schema.json",
				"name":"org.example/demo","version":"2","description":"Demo","title":"Demo server",
				"remotes":[
					{"type":"sse","url":"https://example.org/sse"},
					{"type":"streamable-http","url":"https://example.org/{region}",
					 "variables":{"region":{"default":"eu"}},"headers":[{"name":"X-Key"}]}
				]
			}
		}]}`, plain.Body.String())

		tag := plain.Header().Get("ETag")
		require.NotEmpty(t, tag)
		compressed := request(&c, "br, gzip", tag)
		require.Equal(t, http.StatusOK, compressed.Code)
		require.Equal(t, "gzip", compressed.Header().Get("Content-Encoding"))
		require.NotEqual(t, tag, compressed.Header().Get("ETag"))
		reader, err := gzip.NewReader(compressed.Body)
		require.NoError(t, err)
		body, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		require.Equal(t, plain.Body.Bytes(), body)

		time.Sleep(15 * time.Minute)
		synctest.Wait()
		cached := request(&c, "", tag)
		require.Equal(t, http.StatusNotModified, cached.Code)
		require.Empty(t, cached.Body.String())
	})
}

func TestCatalogRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var c aicatalog.Catalog
		require.Equal(t, http.StatusServiceUnavailable, request(&c, "", "").Code)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		go c.Run(ctx, func(_ context.Context, visit func(apiv0.ServerJSON) error) error {
			switch elapsed := time.Since(start); {
			case elapsed == 0:
				return visit(apiv0.ServerJSON{Name: "org.example/test", Version: "1"})
			case elapsed <= time.Hour:
				if err := visit(apiv0.ServerJSON{Name: "org.example/partial"}); err != nil {
					return err
				}
				return errors.New("offline")
			default:
				return nil
			}
		})
		synctest.Wait()
		first := request(&c, "", "")
		require.Equal(t, http.StatusOK, first.Code)
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		require.Equal(t, first.Body.String(), request(&c, "", "").Body.String())

		time.Sleep(45 * time.Minute)
		synctest.Wait()
		require.Equal(t, http.StatusServiceUnavailable, request(&c, "", "").Code)
		time.Sleep(time.Minute)
		synctest.Wait()
		empty := request(&c, "", first.Header().Get("ETag"))
		require.Equal(t, http.StatusOK, empty.Code)
		require.JSONEq(t, `{"specVersion":"0.9","entries":[]}`, empty.Body.String())
	})
}
