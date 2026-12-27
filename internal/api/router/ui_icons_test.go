package router_test

import (
	"bytes"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/modelcontextprotocol/registry/internal/api/router"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/telemetry"
)

func TestUICachedIcons(t *testing.T) {
	dir := t.TempDir()
	name := strings.Repeat("a", 64) + ".png"
	path := filepath.Join(dir, name)
	var icon bytes.Buffer
	require.NoError(t, png.Encode(&icon, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	require.NoError(t, os.WriteFile(path, icon.Bytes(), 0600))
	metrics, err := telemetry.NewMetrics(noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	for _, cache := range []string{"", dir} {
		mux := http.NewServeMux()
		cfg := &config.Config{JWTPrivateKey: strings.Repeat("ab", 32), UIIconsDir: cache}
		router.NewHumaAPI(cfg, nil, mux, metrics, nil, struct{ database.ModerationStore }{})
		get := func(path string) *httptest.ResponseRecorder {
			res := httptest.NewRecorder()
			mux.ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
			return res
		}
		page := get("/")
		require.Contains(t, page.Header().Get("Content-Security-Policy"), "img-src 'self' data:;")
		require.Equal(t, cache != "", strings.Contains(page.Body.String(), "<html data-thumbnails "))
		require.NotContains(t, page.Body.String(), `src="${escapeAttr(icon.src)}"`)
		res := get("/ui/icons/" + name)
		if cache == "" {
			require.Equal(t, http.StatusNotFound, res.Code)
			continue
		}
		require.Equal(t, http.StatusOK, res.Code)
		require.Equal(t, icon.Bytes(), res.Body.Bytes())
		require.Equal(t, "image/png", res.Header().Get("Content-Type"))
		require.Equal(t, "nosniff", res.Header().Get("X-Content-Type-Options"))
		require.Equal(t, http.StatusNotFound, get("/ui/icons/"+strings.Repeat("b", 64)+".png").Code)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "other.png"), icon.Bytes(), 0600))
		require.Equal(t, http.StatusNotFound, get("/ui/icons/other.png").Code)
		stale := time.Now().Add(-49 * time.Hour)
		require.NoError(t, os.Chtimes(path, stale, stale))
		require.Equal(t, http.StatusNotFound, get("/ui/icons/"+name).Code)
	}
}
