package templates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"

	"github.com/a-h/templ"
	db "github.com/proshik/krill/internal/database/gen"
)

// Only already-rendered, non-secret fragments are versioned. Keep the bytes
// we measured: rendering again could cross an 'ago' boundary.
type pollPart struct {
	body    []byte
	version string
	err     error
}

func renderPart(ctx context.Context, c templ.Component) pollPart {
	var buf bytes.Buffer
	if err := c.Render(ctx, &buf); err != nil {
		return pollPart{err: err}
	}
	sum := sha256.Sum256(buf.Bytes())
	return pollPart{body: buf.Bytes(), version: hex.EncodeToString(sum[:12])}
}

func (p pollPart) Render(_ context.Context, w io.Writer) error {
	if p.err != nil {
		return p.err
	}
	_, err := w.Write(p.body)
	return err
}

func (p pollPart) matches(shown string) bool { return shown != "" && shown == p.version }

// Legacy Git URLs can contain inline credentials or query tokens.
func (c AppCtx) PrivateSource() bool {
	return c.App.SourceType == "dockerfile" && strings.ContainsAny(c.App.GitUrl, "@?#")
}

func livePart(ctx context.Context, c AppCtx) pollPart {
	if c.PrivateSource() {
		return pollPart{}
	}
	return renderPart(ctx, deploymentLive(c))
}

func deploymentParts(ctx context.Context, c AppCtx, deps []db.ListDeploymentSummariesByApplicationRow) (summary, history pollPart) {
	running, failed, success, rest := splitDeployments(deps)
	summary = renderPart(ctx, deploymentSummary(c, running, failed, success, len(deps) == 0))
	history = renderPart(ctx, deploymentHistory(c, rest, len(deps) > 0))
	return summary, history
}

// DeploymentsPoll returns nil for a no-op. Only replacing the list needs an
// in-band swap; the summary and live slots can update independently.
func DeploymentsPoll(ctx context.Context, c AppCtx, shownHistory, shownSummary, shownLive string) (body templ.Component, oobOnly bool) {
	summary, history := deploymentParts(ctx, c, c.Deps)
	live := livePart(ctx, c)
	keepHistory := history.matches(shownHistory)
	keepSummary := summary.matches(shownSummary)
	keepLive := live.matches(shownLive)
	if keepHistory && keepSummary && keepLive {
		return nil, false
	}
	return deploymentChanges(c, summary, history, live, keepHistory, keepSummary, keepLive), keepHistory
}

func initialCanvasPart(ctx context.Context, v CanvasView) pollPart {
	for _, card := range v.Cards {
		// A newer sheet read may have lit a dot that CanvasRefresh would
		// clear. The initial DOM cannot acknowledge that clear yet.
		if card.App && card.NotRunning && card.Pending {
			return pollPart{}
		}
	}
	return renderPart(ctx, CanvasRefresh(v))
}

func CanvasPoll(ctx context.Context, v CanvasView, shown string) templ.Component {
	part := renderPart(ctx, CanvasRefresh(v))
	if part.matches(shown) {
		return nil
	}
	return versionMarker("canvas-live", part, true)
}
