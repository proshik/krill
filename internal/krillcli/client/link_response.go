package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const linkReplyLimit = 128 << 10

var (
	ErrLinkOutcomeUnknown = errors.New("Link write outcome unknown")
	errLinkInvalidReply   = errors.New("invalid or incomplete Link API response")
)

func (c *Client) linkRequest(ctx context.Context, method, path string, in, out any) error {
	_, err := c.linkRequestWith(ctx, c.hc, method, path, in, out)
	return err
}

func (c *Client) linkRequestWith(ctx context.Context, hc *http.Client, method, path string, in, out any) (http.Header, error) {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return nil, errors.New("could not encode Link API request")
		}
		body = bytes.NewReader(data)
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return nil, errors.New("could not construct Link API request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.GetBody = nil // A Link write must not be replayed by the transport.
	}
	write := method != http.MethodGet
	res, err := hc.Do(req)
	if err != nil {
		if write {
			return nil, ErrLinkOutcomeUnknown
		}
		return nil, errors.New("could not reach the Link API")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		if write && !linkDefiniteRefusal(res.StatusCode) {
			return nil, fmt.Errorf("%w (HTTP %d)", ErrLinkOutcomeUnknown, res.StatusCode)
		}
		return nil, linkRefusal(res)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, linkReplyLimit+1))
	defer clear(data)
	if err != nil || len(data) > linkReplyLimit || !decodeLinkReply(data, out, false) {
		if write {
			return nil, ErrLinkOutcomeUnknown
		}
		return nil, errLinkInvalidReply
	}
	return res.Header, nil
}

func linkDefiniteRefusal(status int) bool {
	switch status {
	case 400, 401, 403, 404, 405, 409, 413, 423, 429:
		return true
	}
	return false
}

func linkRefusal(res *http.Response) error {
	status := res.StatusCode
	e := &APIError{HTTPStatus: status, Code: "http_" + strconv.Itoa(status), Message: fmt.Sprintf("Link API refused the request (HTTP %d)", status)}
	if status == 404 {
		e.Message = "Link API or target unavailable (check stock mode, application and organization grant)"
	}
	if status != 409 && status != 423 {
		return e
	}
	const limit = 8 << 10
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	defer clear(data)
	var envelope struct {
		Code string `json:"code"`
	}
	if err == nil && len(data) <= limit && decodeLinkReply(data, &envelope, false) {
		switch {
		case status == 409 && envelope.Code == "already_paired":
			e.Code, e.Message = "already_paired", "the client already has a pair; no invitation was redeemed"
		case status == 423 && envelope.Code == "ingress_gateway_locked":
			e.Code, e.Message = "ingress_gateway_locked", "Link controls are unavailable while the ingress gateway is locked"
		}
	}
	return e
}

func decodeLinkReply(data []byte, out any, exactFields bool) bool {
	if !utf8.Valid(data) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	token, err := d.Token()
	if err != nil || token != json.Delim('{') || !checkLinkJSON(d, token, reflect.TypeOf(out).Elem(), 0) {
		return false
	}
	if _, err := d.Token(); err != io.EOF {
		return false
	}
	if exactFields {
		d = json.NewDecoder(bytes.NewReader(data))
		d.DisallowUnknownFields()
		return d.Decode(out) == nil
	}
	return json.Unmarshal(data, out) == nil
}

type linkJSONField struct {
	typ      reflect.Type
	required bool
}

// encoding/json alone silently overwrites duplicate fields and accepts null for scalars.
func checkLinkJSON(d *json.Decoder, token json.Token, typ reflect.Type, depth int) bool {
	if depth > 64 {
		return false
	}
	if typ != nil && typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if token == nil {
		return typ == nil || typ.Kind() == reflect.Slice && typ != reflect.TypeFor[json.RawMessage]()
	}
	var elem reflect.Type
	switch token {
	case json.Delim('{'):
		fields := make(map[string]linkJSONField)
		if typ != nil {
			switch {
			case typ.Kind() == reflect.Map:
				elem = typ.Elem()
			case typ.Kind() == reflect.Struct && typ != reflect.TypeFor[time.Time]():
				for f := range typ.Fields() {
					name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
					fields[name] = linkJSONField{f.Type, options != "omitempty"}
				}
			}
		}
		seen := make(map[string]bool)
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return false
			}
			fold := foldLinkJSONKey(name)
			field, known := fields[fold]
			if seen[fold] || known && name != fold {
				return false
			}
			seen[fold] = true
			child := elem
			if known {
				child = field.typ
			}
			value, err := d.Token()
			if err != nil || !checkLinkJSON(d, value, child, depth+1) {
				return false
			}
		}
		for name, field := range fields {
			if field.required && !seen[name] {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		if typ != nil && typ.Kind() == reflect.Slice && typ != reflect.TypeFor[json.RawMessage]() {
			elem = typ.Elem()
		}
		for d.More() {
			value, err := d.Token()
			if err != nil || !checkLinkJSON(d, value, elem, depth+1) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	}
	return true
}

func foldLinkJSONKey(key string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return unicode.ToLower(next)
			}
			r = next
		}
	}, key)
}
