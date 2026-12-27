package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/proshik/krill/internal/web"
)

func serveStatic(t *testing.T, target string, hdr http.Header) *httptest.ResponseRecorder {
	t.Helper()
	h, err := embeddedStatic()
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	for k, v := range hdr {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	http.StripPrefix("/static/", h).ServeHTTP(rec, req)
	return rec
}

// Each kind of static file gets its cache policy and a content ETag, so a
// reload revalidates (304) instead of downloading the fonts again.
func TestStaticCachePolicy(t *testing.T) {
	for _, c := range []struct {
		name, target, cache string
	}{
		{"versioned stylesheet", "/static/app.css?v=" + web.AssetVersion, "public, max-age=31536000, immutable"},
		{"versioned script", "/static/app.js?v=" + web.AssetVersion, "public, max-age=31536000, immutable"},
		{"stale version", "/static/app.css?v=0000000000", "no-cache"},
		{"unversioned stylesheet", "/static/app.css", "no-cache"},
		{"version on an uncovered file", "/static/htmx.min.js?v=" + web.AssetVersion, "no-cache"},
		{"font", "/static/fonts/onest-latin.woff2", "public, max-age=2592000"},
		{"script", "/static/htmx.min.js", "no-cache"},
	} {
		rec := serveStatic(t, c.target, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", c.name, rec.Code)
			continue
		}
		if got := rec.Header().Get("Cache-Control"); got != c.cache {
			t.Errorf("%s: Cache-Control %q, want %q", c.name, got, c.cache)
		}
		if et := rec.Header().Get("ETag"); len(et) < 3 || et[0] != '"' || et[len(et)-1] != '"' {
			t.Errorf("%s: ETag %q, want a quoted strong tag", c.name, et)
		}
		if rec.Body.Len() == 0 {
			t.Errorf("%s: empty body", c.name)
		}
	}
}

func TestStaticRevalidation(t *testing.T) {
	for _, target := range []string{"/static/htmx.min.js", "/static/fonts/onest-latin.woff2"} {
		etag := serveStatic(t, target, nil).Header().Get("ETag")
		rec := serveStatic(t, target, http.Header{"If-None-Match": {etag}})
		if rec.Code != http.StatusNotModified {
			t.Errorf("%s: If-None-Match %s gave %d, want 304", target, etag, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("%s: 304 carries a body", target)
		}
		if rec := serveStatic(t, target, http.Header{"If-None-Match": {`"other"`}}); rec.Code != http.StatusOK {
			t.Errorf("%s: a different ETag gave %d, want 200", target, rec.Code)
		}
	}
}

func TestStaticRepresentations(t *testing.T) {
	h, err := embeddedStatic()
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, encoding, tag, byteRange string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/app.js?v="+web.AssetVersion, nil)
		r.Header.Set("Accept-Encoding", encoding)
		if tag != "" {
			r.Header.Set("If-None-Match", tag)
		}
		if byteRange != "" {
			r.Header.Set("Range", byteRange)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		wantCache := cacheImmutable
		if byteRange != "" {
			wantCache = "no-store"
		}
		if w.Header().Get("Vary") != "Accept-Encoding" || (w.Code != 406 && w.Header().Get("Cache-Control") != wantCache) {
			t.Errorf("missing cache policy for %s %q: %v", method, encoding, w.Header())
		}
		return w
	}
	plain := request("GET", "*;q=1, gzip;q=0", "", "")
	etag := plain.Header().Get("ETag")
	zip := request("GET", "br, GZip; q=0.8", etag, "")
	zTag := zip.Header().Get("ETag")
	if plain.Header().Get("Content-Encoding") != "" || zip.Code != 200 || zip.Header().Get("Content-Encoding") != "gzip" || zTag == etag || zTag == "" {
		t.Fatalf("variants: identity %v, gzip %v (%d)", plain.Header(), zip.Header(), zip.Code)
	}
	length := strconv.Itoa(zip.Body.Len())
	if zip.Header().Get("Content-Length") != length || zip.Body.Len() >= plain.Body.Len() {
		t.Error("invalid gzip length")
	}
	zr, err := gzip.NewReader(zip.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	if data, err := io.ReadAll(zr); err != nil || !bytes.Equal(data, plain.Body.Bytes()) {
		t.Fatalf("gzip content: %v", err)
	}
	if w := request("GET", "gzip", zTag, ""); w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != zTag {
		t.Error("gzip failed revalidation")
	}
	if w := request("HEAD", "*", "", ""); w.Body.Len() != 0 || w.Header().Get("Content-Length") != length || w.Header().Get("ETag") != zTag {
		t.Error("HEAD disagrees with GET")
	}
	if w := request("GET", "gzip", "", "bytes=4-8"); w.Code != 206 || w.Body.String() != plain.Body.String()[4:9] || w.Header().Get("ETag") != etag {
		t.Error("expected range of original script")
	}
	if w := request("GET", "gzip;q=0, identity;q=0", "", ""); w.Code != 406 || w.Body.Len() != 0 {
		t.Error("neither variant is acceptable")
	}
	for _, enc := range []string{"xgzip", "gzip;q=0.000", "identity;q=1, gzip;q=0.5"} {
		if w := request("GET", enc, zTag, ""); w.Code != 200 || w.Header().Get("ETag") != etag {
			t.Errorf("expected identity for %q", enc)
		}
	}
}

func TestStaticForcedIdentityCannotReplaceGzip(t *testing.T) {
	target := "/static/app.js?v=" + web.AssetVersion
	plain := serveStatic(t, target, nil)
	zip := serveStatic(t, target, http.Header{"Accept-Encoding": {"gzip"}})
	if zip.Header().Get("Content-Encoding") != "gzip" || zip.Header().Get("Cache-Control") != cacheImmutable {
		t.Fatal("ordinary GET must cache the gzip representation")
	}
	for name, headers := range map[string]http.Header{
		"gzip If-Range": {"Range": {"bytes=4-8"}, "If-Range": {zip.Header().Get("ETag")}},
		"upgrade":       {"Upgrade": {"websocket"}, "Connection": {"Upgrade"}},
	} {
		headers.Set("Accept-Encoding", "gzip")
		w := serveStatic(t, target, headers)
		if w.Code != 200 || w.Header().Get("Content-Encoding") != "" || w.Header().Get("ETag") != plain.Header().Get("ETag") || !bytes.Equal(w.Body.Bytes(), plain.Body.Bytes()) {
			t.Errorf("%s: expected full identity representation, got %d %v", name, w.Code, w.Header())
		}
		if got := w.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: forced identity could be reused for a gzip GET: Cache-Control %q", name, got)
		}
	}
}

func TestStaticMissingFile(t *testing.T) {
	rec := serveStatic(t, "/static/nope.js", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404", rec.Code)
	}
	if rec.Header().Get("ETag") != "" || rec.Header().Get("Cache-Control") != "" {
		t.Errorf("404 carries cache headers: %v", rec.Header())
	}
}
