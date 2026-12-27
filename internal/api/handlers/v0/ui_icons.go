package v0

import (
	"net/http"
	"os"
	"regexp"
	"time"
)

var thumbnailName = regexp.MustCompile(`^[a-f0-9]{64}\.png$`)

// UIIcons serves only generated files from an operator-provided directory.
// A miss must never trigger a fetch or reveal a filesystem error.
func UIIcons(dir string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=300")
		name := r.PathValue("file")
		if !thumbnailName.MatchString(name) {
			http.NotFound(w, r)
			return
		}
		f, err := os.OpenInRoot(dir, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 || time.Since(info.ModTime()) > 48*time.Hour {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		http.ServeContent(w, r, name, info.ModTime(), f)
	})
}
