package boxes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// echoSpeech answers every message with what the connection was opened with.
type echoSpeech struct{}

func (echoSpeech) Relay(_ context.Context, client *websocket.Conn, tenantID, language string, preview bool) error {
	for {
		if _, _, err := client.ReadMessage(); err != nil {
			return nil
		}
		if err := client.WriteJSON(map[string]any{"tenant": tenantID, "language": language, "preview": preview}); err != nil {
			return nil
		}
	}
}

func readEvent(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var event map[string]any
	if err := c.ReadJSON(&event); err != nil {
		t.Fatal(err)
	}
	return event
}

func TestTranscriptionToken(t *testing.T) {
	s := mustSigner()
	now := time.Unix(1_800_000_000, 0)
	tok := s.MintTranscriptionToken("tenant-1", now.Add(TranscriptionTokenTTL))
	if got, err := s.VerifyTranscriptionToken(tok, now); err != nil || got != "tenant-1" {
		t.Fatalf("valid token: %v %v", got, err)
	}
	if _, err := s.VerifyTranscriptionToken(tok, now.Add(2*time.Minute)); err != ErrTokenExpired {
		t.Fatalf("expired token: %v", err)
	}
	forged := strings.Replace(tok, "tenant-1", "tenant-2", 1)
	if _, err := s.VerifyTranscriptionToken(forged, now); err != ErrTokenSig {
		t.Fatalf("token with another tenant: %v", err)
	}
	if _, err := s.VerifyTranscriptionToken(s.MintViewToken("box-1", now.Add(time.Minute)), now); err != ErrTokenFormat {
		t.Fatalf("a view token opened transcription: %v", err)
	}
}

func TestTranscriptionEndpointUsesTheTenantsLanguageAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	tenant, _ := seedTenant(t, h.pool, "voice-owner", PlanPro, 95101)
	if _, err := h.pool.Exec(`UPDATE tenants SET language='zh-Hant' WHERE id=$1`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	token := h.signer.MintTranscriptionToken(tenant.TenantID, time.Now().Add(TranscriptionTokenTTL))
	address := ws + "/v1/transcription?t=" + url.QueryEscape(token) + "&mode=preview"

	if _, response, err := websocket.DefaultDialer.Dial(address, nil); err == nil || response == nil || response.StatusCode != http.StatusServiceUnavailable {
		t.Fatal("without speech to text the endpoint answers 503")
	}
	h.relay.SetTranscription(echoSpeech{})
	if _, response, err := websocket.DefaultDialer.Dial(ws+"/v1/transcription?t=forged", nil); err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatal("a forged token opened transcription")
	}
	conn, _, err := websocket.DefaultDialer.Dial(address, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`))
	if e := readEvent(t, conn); e["tenant"] != tenant.TenantID || e["language"] != "zh-Hant" || e["preview"] != true {
		t.Fatalf("opened with %v", e)
	}
}
