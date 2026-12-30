package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"time"
)

// DefaultSpeechModel turns speech into text when OpenAI.SpeechModel is empty.
const DefaultSpeechModel = "gpt-transcribe"

// speechTimeout bounds one sentence.
const speechTimeout = 60 * time.Second

// Transcribe turns one recording (a WAV file) into text with the OpenAI transcription API or a compatible server.
// languages are what may be spoken in it, likeliest first, as ISO 639-1 ("en", "zh"), none to let the model tell; hint is
// text in the wording and script wanted.
func (o *OpenAI) Transcribe(ctx context.Context, wav []byte, languages []string, hint string) (string, error) {
	if o == nil || o.APIKey == "" {
		return "", ErrNotConfigured
	}
	model := o.SpeechModel
	if model == "" {
		model = DefaultSpeechModel
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	fields := [][2]string{{"model", model}, {"response_format", "json"}, {"prompt", hint}}
	if strings.HasPrefix(model, DefaultSpeechModel) {
		for _, l := range languages {
			fields = append(fields, [2]string{"languages[]", l})
		}
	} else if len(languages) == 1 {
		// Other models (Whisper) write everything in the one language they are given
		fields = append(fields, [2]string{"language", languages[0]})
	}
	for _, f := range fields {
		if f[1] != "" {
			_ = form.WriteField(f[0], f[1])
		}
	}
	file, err := form.CreateFormFile("file", "speech.wav")
	if err != nil {
		return "", err
	}
	_, _ = file.Write(wav)
	if err := form.Close(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, speechTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.base()+"/audio/transcriptions", &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+o.APIKey)
	hc := o.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	res, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", &StatusError{Status: res.StatusCode, Body: strings.TrimSpace(string(raw[:min(len(raw), 2048)]))}
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return strings.TrimSpace(out.Text), nil
}
