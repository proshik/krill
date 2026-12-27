package server

import (
	"bytes"
	"net/http"
	"strconv"

	"github.com/a-h/templ"
	"github.com/proshik/krill/internal/web/flash"
)

// Only opt in at a render site that cannot display credentials. In particular
// a full app sheet is not safe just because its URL looks like a deployment.
func renderPanel(w http.ResponseWriter, r *http.Request, c templ.Component) {
	renderPanelHTML(w, r, c, true)
}

func renderPanelHTML(w http.ResponseWriter, r *http.Request, c templ.Component, allowGzip bool) {
	h := w.Header()
	h.Add("Vary", "Accept-Encoding")
	h.Set("Cache-Control", "no-store")
	if c == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	encoding := panelEncoding(r, allowGzip && flash.From(r.Context()) == nil)
	if encoding == "" {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	var buf bytes.Buffer
	if err := c.Render(r.Context(), &buf); err != nil {
		logFrom(r).Error("render panel", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	data := buf.Bytes()
	if encoding == "gzip" {
		data = gzipBytes(data)
		h.Set("Content-Encoding", "gzip")
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		if _, err := w.Write(data); err != nil {
			logFrom(r).Error("write panel", "err", err)
		}
	}
}

// render renders a templ component as HTML.
func render(w http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = c.Render(r.Context(), w)
}
