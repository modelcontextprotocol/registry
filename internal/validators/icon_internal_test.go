package validators

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type iconTransport func(*http.Request) (*http.Response, error)

func (f iconTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReadIcon(t *testing.T) {
	const src = "https://example.com/logo.png"
	for _, tc := range []struct {
		status, size int
		ok           bool
	}{
		{http.StatusOK, 512 << 10, true},
		{http.StatusOK, 512<<10 + 1, false},
		{http.StatusFound, 10, false},
	} {
		calls := 0
		tr := iconTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			require.Equal(t, http.MethodGet, r.Method)
			require.Equal(t, src, r.URL.String())
			require.Equal(t, http.Header{"Accept": {"image/png, image/jpeg, image/webp"}}, r.Header)
			return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://example.org/elsewhere"}}, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", tc.size)))}, nil
		})
		data, err := readIcon(t.Context(), tr, src)
		require.Equal(t, 1, calls)
		if tc.ok {
			require.NoError(t, err)
			require.Len(t, data, tc.size)
		} else {
			require.Error(t, err)
			require.Empty(t, data)
		}
	}
}
