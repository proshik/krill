package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/proshik/krill/internal/web"
)

// Cache policies for /static. A URL carrying the current AssetVersion names
// fixed content, so it is cached for good; fonts change only with a release
// and are kept for a month; everything else is revalidated on every use and
// answered with 304 while its ETag matches.
const (
	cacheImmutable  = "public, max-age=31536000, immutable"
	cacheFonts      = "public, max-age=2592000"
	cacheRevalidate = "no-cache"
)

// embeddedStatic is the handler for the embedded assets, built once: hashing
// them is cheap but needless to repeat for every router.
var embeddedStatic = sync.OnceValues(func() (http.Handler, error) {
	return staticHandler(web.Static())
})

// ServeContent computes the compressed length itself when Content-Encoding
// isn't set yet. Don't label its 304 or precondition errors as gzip streams.
type gzipAssetWriter struct{ http.ResponseWriter }

func (w gzipAssetWriter) WriteHeader(status int) {
	if status == http.StatusOK {
		w.Header().Set("Content-Encoding", "gzip")
	}
	w.ResponseWriter.WriteHeader(status)
}

func assetETag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func staticHandler(fsys fs.FS) (http.Handler, error) {
	type asset struct {
		etag, gzipETag string
		compressed     []byte
	}
	assets := map[string]asset{}
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		a := asset{etag: assetETag(b)}
		switch path.Ext(name) {
		case ".js", ".css", ".svg":
			a.compressed = gzipBytes(b)
			a.gzipETag = assetETag(a.compressed)
		}
		assets[name] = a
		return nil
	})
	if err != nil {
		return nil, err
	}
	files := http.FileServerFS(fsys)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if a, ok := assets[name]; ok && !strings.HasSuffix(r.URL.Path, "/") {
			h := w.Header()
			if a.compressed != nil {
				h.Add("Vary", "Accept-Encoding")
				switch panelEncoding(r, true) {
				case "gzip":
					a.etag = a.gzipETag
				case "identity":
					a.compressed = nil
				default:
					w.WriteHeader(http.StatusNotAcceptable)
					return
				}
			}
			h.Set("ETag", a.etag)
			switch {
			case a.gzipETag != "" && requiresIdentity(r):
				// A mismatched If-Range can return the entire identity file
				// under the same Accept-Encoding as an ordinary gzip GET.
				h.Set("Cache-Control", "no-store")
			case web.IsVersioned(name) && r.URL.Query().Get("v") == web.AssetVersion:
				h.Set("Cache-Control", cacheImmutable)
			case strings.HasPrefix(name, "fonts/"):
				h.Set("Cache-Control", cacheFonts)
			default:
				h.Set("Cache-Control", cacheRevalidate)
			}
			if a.compressed != nil {
				http.ServeContent(gzipAssetWriter{w}, r, name, time.Time{}, bytes.NewReader(a.compressed))
				return
			}
		}
		files.ServeHTTP(w, r)
	}), nil
}
