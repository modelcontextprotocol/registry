// Command registry-icons builds a fresh, read-only set of UI thumbnails from
// approved /v0.1/servers response pages on stdin. Run outside the API process.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	_ "image/jpeg"
	"image/png"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/modelcontextprotocol/registry/internal/malware"
	"github.com/modelcontextprotocol/registry/internal/validators"
	apiv0 "github.com/modelcontextprotocol/registry/pkg/api/v0"
	"github.com/modelcontextprotocol/registry/pkg/model"
)

func main() {
	out := flag.String("out", "", "new staging directory for generated PNGs")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	err := build(ctx, os.Stdin, *out, validators.FetchIcon)
	cancel()
	if err != nil {
		log.Fatal(err)
	}
}

type fetchFunc func(context.Context, string) ([]byte, error)

func build(ctx context.Context, input io.Reader, out string, fetch fetchFunc) error {
	sources, err := approvedSources(input)
	if err != nil {
		return err
	}
	// Never overwrite or append to a directory that might be serving traffic.
	if err := os.Mkdir(out, 0750); err != nil {
		return err
	}
	written := 0
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := fetch(ctx, src)
		if err != nil {
			continue
		}
		thumb, err := thumbnail(data)
		if err != nil {
			continue
		}
		name := fmt.Sprintf("%x.png", sha256.Sum256([]byte(src)))
		if err := os.WriteFile(filepath.Join(out, name), thumb, 0600); err != nil {
			return err
		}
		written++
	}
	log.Printf("Generated %d thumbnails from %d distinct sources", written, len(sources))
	if written == 0 {
		return errors.New("no usable icons")
	}
	return ctx.Err()
}

// Read the entire selection before contacting any host. A malformed or
// over-budget export must not leave a partially approved refresh.
func approvedSources(input io.Reader) ([]string, error) {
	seen := make(map[string]bool)
	hosts := make(map[string]int)
	var sources []string
	dec := json.NewDecoder(input)
	for {
		var page apiv0.ServerListResponse
		if err := dec.Decode(&page); errors.Is(err, io.EOF) {
			return sources, nil
		} else if err != nil {
			return nil, err
		}
		if page.Servers == nil {
			return nil, errors.New("expected a Registry response with a servers array")
		}
		for _, record := range page.Servers {
			meta := record.Meta.Official
			if meta == nil || !meta.IsLatest || meta.Status != model.StatusActive {
				continue
			}
			for _, icon := range record.Server.Icons {
				src := icon.Src
				host := malware.HostedHost(src)
				if host == "" || seen[src] || hosts[host] >= 100 || isSVG(icon) {
					continue
				}
				if len(sources) >= 10000 {
					return nil, errors.New("icon budget exceeded")
				}
				seen[src] = true
				hosts[host]++
				sources = append(sources, src)
			}
		}
	}
}

func isSVG(icon model.Icon) bool {
	return (icon.MimeType != nil && *icon.MimeType == "image/svg+xml") || strings.HasSuffix(strings.ToLower(icon.Src), ".svg")
}

// Decode only bounded raster inputs. Re-encoding drops metadata and trailing
// data and avoids serving any publisher-supplied bytes directly.
func thumbnail(data []byte) ([]byte, error) {
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if kind != "png" && kind != "jpeg" && kind != "webp" {
		return nil, errors.New("unsupported image type")
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 2048 || cfg.Height > 2048 {
		return nil, errors.New("invalid icon dimensions")
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	const edge = 120 // 40 CSS pixels at 3x
	scale := max(edge, cfg.Width, cfg.Height)
	dst := image.NewRGBA(image.Rect(0, 0, max(1, cfg.Width*edge/scale), max(1, cfg.Height*edge/scale)))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	if err := png.Encode(&buf, dst); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
