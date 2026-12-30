package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
)

type ManualOutcome string

const (
	ManualSent     ManualOutcome = "sent"
	ManualRejected ManualOutcome = "rejected"
	ManualUnknown  ManualOutcome = "unknown"
)

func (s *Service) SendManual(ctx context.Context, token, chatID, text string) ManualOutcome {
	if s.proxyErr != nil {
		return ManualRejected
	}
	client := s.manualClient
	if client == nil {
		client = httpClient
	}
	return sendTelegramManualWith(ctx, client, telegramAPIBase, token, chatID, text)
}

func sendTelegramManualWith(ctx context.Context, client *http.Client, base, token, chatID, text string) ManualOutcome {
	payload, _ := json.Marshal(map[string]string{"chat_id": chatID, "text": text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/bot"+token+"/sendMessage", bytes.NewReader(payload))
	if err != nil {
		return ManualRejected
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return ManualUnknown
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, telegramReplyMax+1))
	if err != nil || len(body) > telegramReplyMax {
		return ManualUnknown
	}
	d := json.NewDecoder(bytes.NewReader(body))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return ManualUnknown
	}
	seen := map[string]bool{}
	var ok bool
	var code int
	for d.More() {
		tok, err := d.Token()
		key, isKey := tok.(string)
		if err != nil || !isKey || seen[key] {
			return ManualUnknown
		}
		seen[key] = true
		var val json.RawMessage
		if d.Decode(&val) != nil {
			return ManualUnknown
		}
		switch key {
		case "ok":
			if bytes.Equal(val, []byte("null")) || json.Unmarshal(val, &ok) != nil {
				return ManualUnknown
			}
		case "error_code":
			if bytes.Equal(val, []byte("null")) || json.Unmarshal(val, &code) != nil {
				return ManualUnknown
			}
		}
	}
	if _, err := d.Token(); err != nil || d.Decode(new(json.RawMessage)) != io.EOF || !seen["ok"] {
		return ManualUnknown
	}
	if resp.StatusCode == http.StatusOK && ok && !seen["error_code"] {
		return ManualSent
	}
	switch resp.StatusCode {
	case 400, 401, 403, 404, 429:
		if !ok && code == resp.StatusCode {
			return ManualRejected
		}
	}
	return ManualUnknown
}
