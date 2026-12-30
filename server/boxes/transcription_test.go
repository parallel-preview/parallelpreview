package boxes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// echoSpeech answers every message with what the connection was opened with.
type echoSpeech struct{}

func (echoSpeech) Relay(_ context.Context, client *websocket.Conn, tenantID string, languages []string, preview bool) error {
	for {
		if _, _, err := client.ReadMessage(); err != nil {
			return nil
		}
		if err := client.WriteJSON(map[string]any{"tenant": tenantID, "languages": strings.Join(languages, ","), "preview": preview}); err != nil {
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
	for _, owner := range []bool{true, false} {
		tok := s.MintTranscriptionToken("tenant-1", owner, now.Add(TranscriptionTokenTTL))
		if got, gotOwner, err := s.VerifyTranscriptionToken(tok, now); err != nil || got != "tenant-1" || gotOwner != owner {
			t.Fatalf("valid token: %v %v %v", got, gotOwner, err)
		}
		if _, _, err := s.VerifyTranscriptionToken(tok, now.Add(2*time.Minute)); err != ErrTokenExpired {
			t.Fatalf("expired token: %v", err)
		}
		forged := strings.Replace(tok, "tenant-1", "tenant-2", 1)
		if _, _, err := s.VerifyTranscriptionToken(forged, now); err != ErrTokenSig {
			t.Fatalf("token with another tenant: %v", err)
		}
		other := s.MintTranscriptionToken("tenant-1", !owner, now.Add(TranscriptionTokenTTL))
		if _, _, err := s.VerifyTranscriptionToken(other[:3]+tok[3:], now); err != ErrTokenSig {
			t.Fatalf("token turned from owner=%v to %v: %v", owner, !owner, err)
		}
	}
	if _, _, err := s.VerifyTranscriptionToken(s.MintViewToken("box-1", now.Add(time.Minute)), now); err != ErrTokenFormat {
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
	token := h.signer.MintTranscriptionToken(tenant.TenantID, true, time.Now().Add(TranscriptionTokenTTL))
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
	if e := readEvent(t, conn); e["tenant"] != tenant.TenantID || e["languages"] != "zh-Hant" || e["preview"] != true {
		t.Fatalf("opened with %v", e)
	}
}

func TestSpokenLanguages(t *testing.T) {
	const arabic, chinese, english = "ar-MA,ar;q=0.9,en-US;q=0.8,en;q=0.7", "zh-TW,zh;q=0.9,en-US;q=0.8,en;q=0.7", "en-US,en;q=0.9"
	for _, tc := range []struct {
		account string
		owner   bool
		browser string
		want    []string
	}{
		// The language an account chose is its owner's, whatever the browser says
		{"zh-Hant", true, chinese, []string{"zh-Hant"}},
		{"zh-Hant", true, english, []string{"zh-Hant"}},
		{"zh-Hant", true, arabic, []string{"zh-Hant"}},
		{"ja", true, chinese, []string{"ja"}},
		{"ko", true, "", []string{"ko"}},
		{"vi", true, "ja", []string{"vi"}},
		// English is also what is saved for a language the app has no words in
		{"en", true, english, []string{"en"}},
		{"en", true, "", []string{"en"}},
		{"en", true, arabic, []string{"ar", "en"}},
		{"en", true, "th-TH", []string{"th"}},
		{"en", true, "en-BD,en-US;q=0.9,en;q=0.8", []string{"en", "bn"}},
		{"", true, chinese, []string{"zh-Hant", "en"}},
		{"", true, "", nil},
		// Someone who came by a link
		{"zh-Hant", false, "", []string{"zh-Hant"}},
		{"zh-Hant", false, english, []string{"zh-Hant"}},
		{"zh-Hant", false, chinese, []string{"zh-Hant"}},
		{"zh-Hant", false, "en-US,en;q=0.9,zh-TW;q=0.8", []string{"zh-Hant"}},
		{"zh-Hant", false, arabic, []string{"ar", "en"}},
		{"zh-Hant", false, "ja", []string{"ja"}},
		{"en", false, chinese, []string{"zh-Hant", "en"}},
	} {
		if got := spokenLanguages(tc.account, tc.owner, tc.browser); !slices.Equal(got, tc.want) {
			t.Errorf("account %q, owner %v, browser %q: %q, want %q", tc.account, tc.owner, tc.browser, got, tc.want)
		}
	}
}

func TestTranscriptionFollowsTheTalkersBrowserAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	h.relay.SetTranscription(echoSpeech{})
	tenant, _ := seedTenant(t, h.pool, "voice-thai", PlanPro, 95102)
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	for _, tc := range []struct {
		account string
		owner   bool
		want    string
	}{{"en", true, "th,en"}, {"zh-Hant", false, "th,en"}, {"zh-Hant", true, "zh-Hant"}} {
		if _, err := h.pool.Exec(`UPDATE tenants SET language=$2 WHERE id=$1`, tenant.TenantID, tc.account); err != nil {
			t.Fatal(err)
		}
		token := h.signer.MintTranscriptionToken(tenant.TenantID, tc.owner, time.Now().Add(TranscriptionTokenTTL))
		conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/transcription?t="+url.QueryEscape(token),
			http.Header{"Accept-Language": {"th-TH,th;q=0.9,en-US;q=0.8,en;q=0.7"}})
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`))
		if e := readEvent(t, conn); e["languages"] != tc.want {
			t.Errorf("account %s, owner %v: %v, want %s", tc.account, tc.owner, e["languages"], tc.want)
		}
		conn.Close()
	}
}
