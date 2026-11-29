//go:build ignore

// Run the Chromium regression against the real Link template and embedded assets:
//
//	go run scripts/relay-client-card-fixture.go
//
// Node must be able to resolve an installed playwright package (e.g. via
// NODE_PATH). If using an existing Chromium from another Playwright version,
// set CHROMIUM_EXECUTABLE_PATH to its executable.
package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	db "github.com/proshik/krill/internal/database/gen"
	"github.com/proshik/krill/internal/web"
	"github.com/proshik/krill/internal/web/i18n"
	"github.com/proshik/krill/internal/web/templates"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	now := time.Date(2026, 11, 29, 12, 30, 0, 0, time.UTC)
	expires := now.AddDate(1, 0, 0)
	services := []templates.LinkServiceRow{{
		Path: "demo/staging/worker",
		Dests: []templates.LinkServiceDest{
			{Dest: "api.example.test:443", Allowed: true, Up: 1024, Down: 2048},
			{Dest: "old.example.test:443"},
		},
	}}
	longService := templates.LinkServiceRow{
		Path: "demo/staging/" + strings.Repeat("longworker", 12),
		Dests: []templates.LinkServiceDest{{
			Dest:    strings.Repeat("longdestination", 4) + "." + strings.Repeat("longdestination", 4) + ".example.test:443",
			Allowed: true,
		}},
	}
	peers := []templates.LinkPeerRow{
		{ID: 1, Name: "edge-one", Connected: true, From: "[2001:db8::1]:49152", Since: now, Version: "v1.2.3", Latency: 12 * time.Millisecond, CertNotAfter: expires, Services: services,
			RefusalCategory: "duplicate", RefusalFrom: "192.0.2.1:49153", RefusalAt: now},
		{ID: 2, Name: "edge-long", Connected: true, From: "192.0.2.2:49152", Since: now, Version: "v1.2.3", CertNotAfter: expires, Services: []templates.LinkServiceRow{longService},
			RefusalCategory: "incompatible", RefusalProto: 99, RefusalAt: now},
		{ID: 3, Name: "edge-idle", LastSeen: now, CertNotAfter: expires},
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(web.Static())))
	mux.HandleFunc("GET /orgs/1/link", func(w http.ResponseWriter, r *http.Request) {
		v := templates.LinkView{Available: true, Role: "relay", LinkHost: "relay.example.test", DefaultAddr: "relay.example.test:443", Peers: peers}
		switch r.URL.Query().Get("view") {
		case "empty":
			v.Peers = nil
		case "client":
			v = templates.LinkView{Available: true, Role: "client", RelayEgress: true, Services: services}
		}
		ctx := i18n.WithLocale(r.Context(), "en")
		var html bytes.Buffer
		if err := templates.Link(db.Organization{ID: 1, Name: "Demo"}, "owner", v).Render(ctx, &html); err != nil {
			log.Printf("render Link: %v", err)
			http.Error(w, "render Link failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(html.Bytes())
	})
	// There are no mutation handlers, even if the browser test is interrupted.
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "scripts/relay-client-card.browser.js", server.URL+"/orgs/1/link")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	// Give Playwright a chance to close its Chromium process before killing Node.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 5 * time.Second
	return errors.Join(cmd.Run(), ctx.Err())
}
