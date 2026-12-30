package api

import (
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const DestinationInputLimit = 8192

type DestinationTarget struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
	Region   string `json:"region"`
	Bucket   string `json:"bucket"`
}

type DestinationCredentials struct {
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

type DestinationApply struct {
	DestinationTarget
	DestinationCredentials
	Confirmation string `json:"confirmation"`
}

type DestinationIDInput struct {
	ID int64 `json:"id"`
}

type DestinationToolDelete struct {
	DestinationIDInput
	DestinationDelete
}

func DecodeDestinationID(raw []byte) (DestinationIDInput, error) {
	var in DestinationIDInput
	if !destinationJSON(raw, map[string]any{"id": &in.ID}) || in.ID <= 0 {
		return in, Invalid("invalid_destination_id")
	}
	return in, nil
}

func DecodeDestinationToolDelete(raw []byte) (DestinationToolDelete, error) {
	var in DestinationToolDelete
	if !destinationJSON(raw, map[string]any{"id": &in.ID, "confirm_id": &in.ConfirmID, "expected_revision": &in.ExpectedRevision}) || in.ID <= 0 {
		return in, Invalid("invalid_destination_request")
	}
	return in, nil
}

type DestinationDelete struct {
	ExpectedRevision string `json:"expected_revision"`
	ConfirmID        int64  `json:"confirm_id"`
}

var (
	destinationBucket       = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	destinationRegion       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	destinationLabel        = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	destinationRevision     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	decimalID               = regexp.MustCompile(`^[1-9][0-9]*$`)
	destinationConfirmation = regexp.MustCompile(`^[A-Z2-7]{26}$`)
)

func ParseDestinationID(text string) (int64, error) {
	if decimalID.MatchString(text) {
		if id, err := strconv.ParseInt(text, 10, 64); err == nil {
			return id, nil
		}
	}
	return 0, Invalid("invalid_destination_id")
}

func NormalizeDestination(t DestinationTarget, bearer bool) (DestinationTarget, error) {
	t.Name = strings.TrimSpace(t.Name)
	if t.Name == "" || len(t.Name) > 120 || !utf8.ValidString(t.Name) || strings.ContainsFunc(t.Name, unicode.IsControl) ||
		!destinationBucket.MatchString(t.Bucket) || strings.Contains(t.Bucket, "..") {
		return DestinationTarget{}, Invalid("invalid_destination_target")
	}
	if t.Region == "" && !bearer {
		t.Region = "us-east-1"
	}
	if !destinationRegion.MatchString(t.Region) {
		return DestinationTarget{}, Invalid("invalid_destination_target")
	}
	if t.Endpoint != "" {
		endpoint, ok := canonicalDestinationEndpoint(t.Endpoint, bearer)
		if !ok {
			return DestinationTarget{}, Invalid("invalid_destination_target")
		}
		t.Endpoint = endpoint
	}
	return t, nil
}

func canonicalDestinationEndpoint(raw string, bearer bool) (string, bool) {
	if len(raw) > 1024 || strings.ContainsAny(raw, "?#\\%") {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || u.Hostname() == "" || (u.Scheme != "https" && (bearer || u.Scheme != "http")) || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.String()
	} else {
		if len(host) > 253 || strings.ContainsAny(u.Host, "[]") {
			return "", false
		}
		for _, label := range strings.Split(host, ".") {
			if !destinationLabel.MatchString(label) {
				return "", false
			}
		}
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
		if u.Scheme == "https" && n == 443 || u.Scheme == "http" && n == 80 {
			port = ""
		} else {
			port = strconv.FormatUint(n, 10)
		}
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return u.Scheme + "://" + host, true
}

func destinationJSON(raw []byte, fields map[string]any) bool {
	return len(raw) <= DestinationInputLimit && validRuntimeUnicode(raw) && exactObject(raw, fields) && len(fields) == 0
}

func destinationTargetFields(t *DestinationTarget) map[string]any {
	return map[string]any{"name": &t.Name, "endpoint": &t.Endpoint, "region": &t.Region, "bucket": &t.Bucket}
}

func DecodeDestinationTarget(raw []byte) (DestinationTarget, error) {
	var t DestinationTarget
	if !destinationJSON(raw, destinationTargetFields(&t)) {
		return DestinationTarget{}, Invalid("invalid_destination_target")
	}
	return NormalizeDestination(t, true)
}

func DecodeDestinationApply(raw []byte) (DestinationApply, error) {
	var a DestinationApply
	fields := destinationTargetFields(&a.DestinationTarget)
	fields["access_key"], fields["secret_key"], fields["confirmation"] = &a.AccessKey, &a.SecretKey, &a.Confirmation
	if !destinationJSON(raw, fields) {
		return DestinationApply{}, Invalid("invalid_destination_request")
	}
	return a, nil
}

func DecodeDestinationDelete(raw []byte) (DestinationDelete, error) {
	var d DestinationDelete
	if !destinationJSON(raw, map[string]any{"confirm_id": &d.ConfirmID, "expected_revision": &d.ExpectedRevision}) {
		return DestinationDelete{}, Invalid("invalid_destination_request")
	}
	return d, nil
}
