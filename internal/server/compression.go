package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

func requiresIdentity(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" || r.Header.Get("Range") != ""
}

// The only encodings we offer are gzip and identity. An explicit coding
// overrides '*', even at q=0. Leave byte offsets relative to the original file.
func panelEncoding(r *http.Request, allowGzip bool) string {
	allowGzip = allowGzip && (r.Method == http.MethodGet || r.Method == http.MethodHead) && !requiresIdentity(r)
	gzipQ, identityQ, wildcard := -1.0, -1.0, -1.0
	for _, line := range r.Header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(line, ",") {
			name, weight, hasWeight := strings.Cut(item, ";")
			q := 1.0
			if hasWeight {
				key, value, _ := strings.Cut(weight, "=")
				v, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
				if !strings.EqualFold(strings.TrimSpace(key), "q") || err != nil || !(v >= 0 && v <= 1) {
					v = 0
				}
				q = v
			}
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "gzip", "x-gzip":
				gzipQ = q
			case "identity":
				identityQ = q
			case "*":
				wildcard = q
			}
		}
	}
	if gzipQ < 0 {
		gzipQ = wildcard
	}
	if allowGzip && gzipQ > 0 && gzipQ >= identityQ {
		return "gzip"
	}
	if identityQ == 0 || (identityQ < 0 && wildcard == 0) {
		return ""
	}
	return "identity"
}

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

func gzipBytes(data []byte) []byte {
	var out bytes.Buffer
	z := gzipWriters.Get().(*gzip.Writer)
	z.Reset(&out)
	// A bytes.Buffer cannot fail a write.
	_, _ = z.Write(data)
	_ = z.Close()
	z.Reset(io.Discard)
	gzipWriters.Put(z)
	return out.Bytes()
}
