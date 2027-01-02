package validators

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// FetchIcon makes one anonymous, pinned HTTPS request for the offline icon
// builder. Never call it from a listing or thumbnail request.
func FetchIcon(ctx context.Context, src string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tr := hostedTransport(ctx, src, net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext)
	if tr == nil {
		return nil, errors.New("unavailable icon host")
	}
	defer tr.CloseIdleConnections()
	return readIcon(ctx, tr, src)
}

func readIcon(ctx context.Context, tr http.RoundTripper, src string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/webp")
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("icon returned HTTP %d", resp.StatusCode)
	}
	const limit = 512 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("icon exceeds 512 KiB")
	}
	return data, nil
}
