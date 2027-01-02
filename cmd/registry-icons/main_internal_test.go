package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func TestBuildThumbnails(t *testing.T) {
	const src = "https://example.com/logo.png"
	var input bytes.Buffer
	for _, entry := range []struct {
		src    string
		status model.Status
		latest bool
	}{
		{src, model.StatusActive, true},
		{src, model.StatusActive, true},
		{"https://example.com/unavailable.png", model.StatusActive, true},
		{"https://example.com/old.png", model.StatusActive, false},
		{"https://example.com/removed.png", model.StatusDeleted, true},
		{"https://example.com/vector.svg", model.StatusActive, true},
		{"http://example.com/image.png", model.StatusActive, true},
	} {
		page := apiv0.ServerListResponse{Servers: []apiv0.ServerResponse{{
			Server: apiv0.ServerJSON{Icons: []model.Icon{{Src: entry.src}}},
			Meta:   apiv0.ResponseMeta{Official: &apiv0.RegistryExtensions{Status: entry.status, IsLatest: entry.latest}},
		}}}
		require.NoError(t, json.NewEncoder(&input).Encode(page))
	}
	var original bytes.Buffer
	im := image.NewNRGBA(image.Rect(0, 0, 300, 600))
	im.Set(150, 300, color.White)
	require.NoError(t, png.Encode(&original, im))
	original.WriteString("untrusted trailing bytes")
	var requests []string
	fetch := func(_ context.Context, u string) ([]byte, error) {
		requests = append(requests, u)
		if u != src {
			return nil, os.ErrNotExist
		}
		return original.Bytes(), nil
	}
	dir := filepath.Join(t.TempDir(), "icons")
	require.NoError(t, build(t.Context(), &input, dir, fetch))
	require.Equal(t, []string{src, "https://example.com/unavailable.png"}, requests)
	filename := fmt.Sprintf("%x.png", sha256.Sum256([]byte(src)))
	data, err := os.ReadFile(filepath.Join(dir, filename))
	require.NoError(t, err)
	require.NotContains(t, string(data), "untrusted trailing bytes")
	result, err := png.Decode(bytes.NewReader(data))
	require.NoError(t, err)
	require.Equal(t, image.Rect(0, 0, 60, 120), result.Bounds())
	require.ErrorIs(t, build(t.Context(), strings.NewReader(`{"servers":[]}`), dir, fetch), os.ErrExist)
}

func TestRejectInvalidThumbnailInputs(t *testing.T) {
	var wide bytes.Buffer
	require.NoError(t, png.Encode(&wide, image.NewGray(image.Rect(0, 0, 2049, 2))))
	for _, src := range [][]byte{wide.Bytes(), []byte("<svg/>"), wide.Bytes()[:30]} {
		_, err := thumbnail(src)
		require.Error(t, err)
	}
	for _, invalid := range []string{"{", "null", `{"error":"unavailable"}`, `{"servers":null}`} {
		_, err := approvedSources(strings.NewReader(`{"servers":[]} ` + invalid))
		require.Error(t, err)
	}
}
