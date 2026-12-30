// Package speech turns what a person says while reviewing into text, with a transcription API that takes one
// recording at a time (OpenAI's, or a compatible server such as a local Whisper).
//
// The app speaks the OpenAI Realtime transcription events over one WebSocket (/v1/transcription): it cuts the
// microphone into sentences, sends each as input_audio_buffer.append (base64 PCM16, 24 kHz, mono) and
// input_audio_buffer.commit, and gets input_audio_buffer.committed and then
// conversation.item.input_audio_transcription.completed (or .failed) with the same item_id.
package speech

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"sync"

	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

const (
	sampleRate = 24000
	// maxSentence is the most audio one commit may hold (two minutes).
	maxSentence = 2 * 60 * sampleRate * 2
	// atOnce is how many sentences of one connection are transcribed at the same time.
	atOnce = 3
)

// Transcriber turns one WAV recording into text.
type Transcriber interface {
	Transcribe(ctx context.Context, wav []byte, languages []string, hint string) (string, error)
}

// Sentences answers a transcription WebSocket sentence by sentence.
type Sentences struct{ Transcriber Transcriber }

type event struct {
	Type       string      `json:"type"`
	Audio      string      `json:"audio,omitempty"`
	ItemID     string      `json:"item_id,omitempty"`
	Transcript *string     `json:"transcript,omitempty"`
	Error      *eventError `json:"error,omitempty"`
}

type eventError struct {
	Message string `json:"message"`
}

// Relay serves one app connection until it closes. languages are what the person may be speaking, likeliest first
// (lang.Spoken describes them), none to let the model tell. preview asks for words while a sentence is still being said,
// which this kind of transcription cannot give: that connection stays open and silent.
func (s Sentences) Relay(ctx context.Context, client *websocket.Conn, tenantID string, languages []string, preview bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	client.SetReadLimit(maxSentence * 2)
	var (
		writing sync.Mutex
		working sync.WaitGroup
		audio   []byte
		slots   = make(chan struct{}, atOnce)
	)
	defer working.Wait()
	send := func(e event) {
		writing.Lock()
		defer writing.Unlock()
		_ = client.WriteJSON(e)
	}
	codes, hint := modelLanguages(languages)
	for n := 1; ; {
		_, raw, err := client.ReadMessage()
		if err != nil {
			cancel()
			return nil
		}
		var e event
		if preview || json.Unmarshal(raw, &e) != nil {
			continue
		}
		switch e.Type {
		case "input_audio_buffer.append":
			pcm, err := base64.StdEncoding.DecodeString(e.Audio)
			if err != nil || len(audio)+len(pcm) > maxSentence {
				return fmt.Errorf("bad audio: %d bytes after %d, %v", len(pcm), len(audio), err)
			}
			audio = append(audio, pcm...)
		case "input_audio_buffer.clear":
			audio = nil
		case "input_audio_buffer.commit":
			item, wav := fmt.Sprintf("item_%d", n), wavFile(audio)
			n++
			audio = nil
			send(event{Type: "input_audio_buffer.committed", ItemID: item})
			working.Add(1)
			go func() {
				defer working.Done()
				slots <- struct{}{}
				defer func() { <-slots }()
				text, err := s.Transcriber.Transcribe(ctx, wav, codes, hint)
				if err != nil {
					if ctx.Err() == nil {
						log.Printf("[speech] tenant=%s: %v", tenantID, err)
						send(event{Type: "conversation.item.input_audio_transcription.failed", ItemID: item, Error: &eventError{Message: "the transcription service did not answer"}})
					}
					return
				}
				if chinese(languages) {
					text = traditional(text)
				}
				send(event{Type: "conversation.item.input_audio_transcription.completed", ItemID: item, Transcript: &text})
			}()
		}
	}
}

// modelLanguages are the languages as a transcription model takes them: ISO 639-1, plus, for someone likeliest to speak
// Chinese, a hint for the script (which the model follows most of the time: see traditional).
func modelLanguages(languages []string) (codes []string, hint string) {
	for _, l := range languages {
		if l == lang.ZhHant {
			l = "zh"
		}
		codes = append(codes, l)
	}
	if len(languages) > 0 && languages[0] == lang.ZhHant {
		hint = "以下是台灣人說的話，用繁體中文寫下來。"
	}
	return codes, hint
}

// chinese reports whether Chinese characters in the text are Chinese to be written in Traditional ones, and not the
// Japanese of someone likelier to speak that.
func chinese(languages []string) bool {
	zh, ja := slices.Index(languages, lang.ZhHant), slices.Index(languages, lang.Ja)
	return zh >= 0 && (ja < 0 || zh < ja)
}

// wavFile wraps 24 kHz mono PCM16 in a WAV header.
func wavFile(pcm []byte) []byte {
	var b bytes.Buffer
	b.Grow(44 + len(pcm))
	u32 := func(v int) { _ = binary.Write(&b, binary.LittleEndian, uint32(v)) }
	u16 := func(v int) { _ = binary.Write(&b, binary.LittleEndian, uint16(v)) }
	b.WriteString("RIFF")
	u32(36 + len(pcm))
	b.WriteString("WAVEfmt ")
	u32(16)
	u16(1) // PCM
	u16(1) // mono
	u32(sampleRate)
	u32(sampleRate * 2)
	u16(2)
	u16(16)
	b.WriteString("data")
	u32(len(pcm))
	b.Write(pcm)
	return b.Bytes()
}
