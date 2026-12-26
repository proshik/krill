package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"slices"
	"time"

	"github.com/proshik/krill/internal/link"
	"github.com/proshik/krill/internal/panel"
)

type IngressCommand struct {
	Host           string `json:"host"`
	Peer           string `json:"peer"`
	ExpectedPeerID int64  `json:"expected_peer_id"`
	RequestID      string `json:"request_id"`
	ExpectedHead   string `json:"expected_head"`
	OperationID    string `json:"operation_id"`
	Attempt        int    `json:"attempt"`
}

type IngressStep struct {
	State   string    `json:"state"`
	Reason  string    `json:"reason,omitempty"`
	Attempt int       `json:"attempt,omitempty"`
	At      time.Time `json:"at"`
}

type IngressResult struct {
	Changed     *bool         `json:"changed,omitempty"`
	Head        string        `json:"head,omitempty"`
	OperationID string        `json:"operation_id,omitempty"`
	RequestID   string        `json:"request_id,omitempty"`
	Host        string        `json:"host,omitempty"`
	Prepare     *IngressStep  `json:"prepare,omitempty"`
	ExpiresAt   *time.Time    `json:"expires_at,omitempty"`
	Start       *IngressStep  `json:"start,omitempty"`
	Deadline    *time.Time    `json:"deadline,omitempty"`
	GatewayTask string        `json:"gateway_task,omitempty"`
	Confirm     *IngressStep  `json:"confirm,omitempty"`
	Returns     []IngressStep `json:"returns,omitempty"`
	Released    bool          `json:"released,omitempty"`
	DirectTLS   string        `json:"direct_tls,omitempty"`
	Accepted    bool          `json:"accepted,omitempty"`
}

type IngressLifecycle func(context.Context, Identity, string, IngressCommand) (IngressResult, error)

func (s *Service) SetIngressLifecycle(fn IngressLifecycle) { s.ingressLifecycle = fn }

func IngressFields(verb string) []string {
	switch verb {
	case "reserve", "release":
		return []string{"host", "peer", "expected_peer_id"}
	case "prepare":
		return []string{"request_id", "expected_head"}
	case "start", "confirm", "operation":
		return []string{"operation_id"}
	case "return":
		return []string{"operation_id", "attempt"}
	}
	return nil
}

var ingressID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Each transport supplies a flat object. Reject duplicates and case aliases
// rather than letting a second spelling override the operator's precondition.
func decodeIngress(verb string, raw []byte) (in IngressCommand, ok bool) {
	fields := IngressFields(verb)
	if len(fields) == 0 || len(raw) > 4096 {
		return
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return
		}
		name, valid := key.(string)
		if !valid {
			return
		}
		i := slices.Index(fields, name)
		if i < 0 {
			return
		}
		fields = slices.Delete(fields, i, i+1)
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return
		}
	}
	if _, err := d.Token(); err != nil || len(fields) != 0 || d.Decode(new(json.RawMessage)) != io.EOF || json.Unmarshal(raw, &in) != nil {
		return
	}
	switch verb {
	case "reserve", "release":
		var err error
		in.Host, err = panel.NormalizeHost(in.Host)
		ok = err == nil && link.ValidPeerName(in.Peer) && in.ExpectedPeerID > 0
	case "prepare":
		ok = ingressID.MatchString(in.RequestID) && (in.ExpectedHead == "none" || ingressID.MatchString(in.ExpectedHead))
	default:
		ok = (ingressID.MatchString(in.OperationID) || verb == "operation" && in.OperationID == "current") && (verb != "return" || in.Attempt > 0)
	}
	return
}

func (s *Service) LinkIngressCommand(ctx context.Context, id Identity, verb string, raw []byte) (IngressResult, error) {
	if !id.CanOperateLink() {
		return IngressResult{}, Forbidden("Link ingress requires a live operator")
	}
	in, valid := decodeIngress(verb, raw)
	if !valid {
		return IngressResult{}, Invalid("expected valid Link ingress arguments")
	}
	if s.ingressLifecycle == nil {
		return IngressResult{}, Unavailable("installed ingress controller is unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return s.ingressLifecycle(ctx, id, verb, in)
}
