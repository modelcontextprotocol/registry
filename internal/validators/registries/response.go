package registries

import (
	"encoding/json"
	"fmt"
	"io"
)

// Bound the decompressed bytes read for each metadata or README response.
// Read one extra byte so a truncated ownership marker is never accepted.
const maxPackageResponseBytes = 5 << 20 // 5 MiB

func readPackageResponse(body io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxPackageResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxPackageResponseBytes {
		return nil, fmt.Errorf("package response exceeds %d bytes", maxPackageResponseBytes)
	}
	return data, nil
}

func decodePackageResponse(body io.Reader, dst any) error {
	data, err := readPackageResponse(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, dst)
}
