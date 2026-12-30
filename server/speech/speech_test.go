package speech

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/ai"
)

type fakeModel func(wav []byte, languages []string, hint string) (string, error)

func (f fakeModel) Transcribe(_ context.Context, wav []byte, languages []string, hint string) (string, error) {
	return f(wav, languages, hint)
}

func dial(t *testing.T, s Sentences, languages []string, preview bool) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = s.Relay(r.Context(), conn, "t1", languages, preview)
	}))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func say(t *testing.T, c *websocket.Conn, pcm []byte) {
	t.Helper()
	for _, e := range []event{{Type: "input_audio_buffer.append", Audio: base64.StdEncoding.EncodeToString(pcm)}, {Type: "input_audio_buffer.commit"}} {
		if err := c.WriteJSON(e); err != nil {
			t.Fatal(err)
		}
	}
}

func hear(t *testing.T, c *websocket.Conn) event {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	var e event
	if err := c.ReadJSON(&e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTraditionalChineseAccountsReadTraditionalCharacters(t *testing.T) {
	const simplified = "按钮反应，按下预约之后，要等一秒多才会变。"
	const inTraditional = "按鈕反應，按下預約之後，要等一秒多才會變。"
	for languages, want := range map[string]string{"zh-Hant": inTraditional, "en,zh-Hant": inTraditional, "en": simplified, "ja,zh-Hant": simplified, "": simplified} {
		conn := dial(t, Sentences{fakeModel(func([]byte, []string, string) (string, error) { return simplified, nil })}, strings.Split(languages, ","), false)
		say(t, conn, []byte{1, 1})
		hear(t, conn) // committed
		if got := *hear(t, conn).Transcript; got != want {
			t.Errorf("%s: %q", languages, got)
		}
	}
	for _, same := range []string{"按下預約之後，要等一秒多才會變，先讓按鈕馬上有反應。", "皇后的頭髮乾了，裡面只剩一隻。", "Tap Book, then 確認"} {
		if got := traditional(same); got != same {
			t.Errorf("%q became %q", same, got)
		}
	}
}

func TestEachSentenceComesBackAsText(t *testing.T) {
	first := make(chan struct{})
	conn := dial(t, Sentences{fakeModel(func(wav []byte, languages []string, hint string) (string, error) {
		if !slices.Equal(languages, []string{"zh", "en"}) || hint == "" || string(wav[:4]) != "RIFF" || len(wav) != 44+4 {
			t.Errorf("languages=%q hint=%q wav=%d bytes", languages, hint, len(wav))
		}
		if bytes.HasSuffix(wav, []byte{1, 1, 1, 1}) {
			<-first
			return "這顆鈕太小", nil
		}
		defer close(first)
		return "顏色也不對", nil
	})}, []string{"zh-Hant", "en"}, false)
	say(t, conn, []byte{1, 1, 1, 1})
	say(t, conn, []byte{2, 2, 2, 2})

	got := map[string]string{}
	var order []string
	for len(got) < 2 {
		switch e := hear(t, conn); e.Type {
		case "input_audio_buffer.committed":
			order = append(order, e.ItemID)
		case "conversation.item.input_audio_transcription.completed":
			got[e.ItemID] = *e.Transcript
		default:
			t.Fatalf("event %+v", e)
		}
	}
	if len(order) != 2 || got[order[0]] != "這顆鈕太小" || got[order[1]] != "顏色也不對" {
		t.Fatalf("order=%v texts=%v", order, got)
	}
}

func TestAFailedSentenceSaysSoAndTheNextStillWorks(t *testing.T) {
	calls := 0
	conn := dial(t, Sentences{fakeModel(func([]byte, []string, string) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("down")
		}
		return "ok", nil
	})}, []string{"en"}, false)
	say(t, conn, []byte{1, 1})
	if e := hear(t, conn); e.Type != "input_audio_buffer.committed" {
		t.Fatalf("event %+v", e)
	}
	if e := hear(t, conn); e.Type != "conversation.item.input_audio_transcription.failed" || e.Error == nil {
		t.Fatalf("event %+v", e)
	}
	say(t, conn, []byte{2, 2})
	hear(t, conn)
	if e := hear(t, conn); e.Transcript == nil || *e.Transcript != "ok" {
		t.Fatalf("event %+v", e)
	}
}

func TestOnlyALikelyChineseSpeakerGetsTheChineseHint(t *testing.T) {
	for _, languages := range [][]string{{"th", "en"}, {"en", "zh-Hant"}, nil} {
		if codes, hint := modelLanguages(languages); hint != "" || len(codes) != len(languages) {
			t.Errorf("%q: %q %q", languages, codes, hint)
		}
	}
}

func TestOpenAITranscriptionRequest(t *testing.T) {
	for _, tc := range []struct {
		model, sent string
		languages   []string
		want, one   []string // languages[], language
	}{
		{"", ai.DefaultSpeechModel, []string{"ja"}, []string{"ja"}, nil},
		{"", ai.DefaultSpeechModel, []string{"ar", "en"}, []string{"ar", "en"}, nil},
		{"", ai.DefaultSpeechModel, nil, nil, nil},
		{"whisper-1", "whisper-1", []string{"ja"}, nil, []string{"ja"}},
		{"whisper-1", "whisper-1", []string{"ar", "en"}, nil, nil},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer k" {
				t.Errorf("%s %s", r.URL.Path, r.Header.Get("Authorization"))
			}
			file, _, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			wav, _ := io.ReadAll(file)
			if r.FormValue("model") != tc.sent || !slices.Equal(r.Form["languages[]"], tc.want) || !slices.Equal(r.Form["language"], tc.one) || r.Form.Has("prompt") || string(wav) != "wav" {
				t.Errorf("%s %q: form %v, file %q", tc.model, tc.languages, r.Form, wav)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"text": " はい "})
		}))
		text, err := (&ai.OpenAI{APIKey: "k", BaseURL: srv.URL + "/v1/", SpeechModel: tc.model}).Transcribe(context.Background(), []byte("wav"), tc.languages, "")
		srv.Close()
		if err != nil || text != "はい" {
			t.Fatalf("%q %v", text, err)
		}
	}
}
