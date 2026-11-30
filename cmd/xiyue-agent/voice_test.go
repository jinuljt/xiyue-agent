package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixtureWAV() []byte {
	wav := []byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00\x01\x00\x02\x00")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	return wav
}

func TestVoiceTurnUsesConfiguredASRAndModelBeforePlayback(t *testing.T) {
	wav := fixtureWAV()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			file, info, err := r.FormFile("file")
			if err != nil {
				t.Errorf("missing audio: %v", err)
				w.WriteHeader(400)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil || !bytes.Equal(wav, data) || info.Filename != "utterance.wav" ||
				r.FormValue("model") != "sensevoice" || r.Header.Get("Authorization") != "Bearer synthetic" {
				t.Error("wrong transcription inputs")
			}
			_, _ = io.WriteString(w, `{"text":"你好，喜悦"}`)
		case "/v1/chat/completions":
			data, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(data), "你好，喜悦") {
				t.Error("model did not receive recognized text")
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"你好呀"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p, err := openPlatform(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	input := settingsInput(p.snapshot().Settings)
	input.ASR = ServiceInput{Provider: "sensevoice", Endpoint: server.URL + "/v1", APIKey: "synthetic"}
	input.LLM = ServiceInput{Provider: "custom", Endpoint: server.URL + "/v1", Model: "fixture-model"}
	if err := p.saveSettings(input); err != nil {
		t.Fatal(err)
	}
	var spoken string
	v := &voiceRuntime{speak: func(_ context.Context, text string) error { spoken = text; return nil }}
	h := (&api{platform: p, voice: v}).routes()
	run := func(body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/api/voice/turn", bytes.NewReader(body))
		req.Header.Set("Content-Type", "audio/wav")
		req.Header.Set("X-Xiyue-Request", "console")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if got := run(wav[:len(wav)-1]); got.Code != 400 {
		t.Fatalf("invalid wav returned %d", got.Code)
	}
	got := run(wav)
	if got.Code != 200 || spoken != "你好呀" {
		t.Fatalf("unexpected turn: %d %s / %q", got.Code, got.Body, spoken)
	}
	status, err := json.Marshal(v.status())
	if err != nil || !bytes.Contains(status, []byte(`"stage":"completed"`)) || bytes.Contains(status, []byte(spoken)) {
		t.Fatalf("unexpected voice status: %s", status)
	}
	if p.snapshot().Settings.SetupComplete {
		t.Fatal("a WAV probe cannot mark the actual wake-word setup complete")
	}
}

func TestDeviceDialogueUsesOneWakeCueAndRetainsModelContext(t *testing.T) {
	transcripts := []string{"我叫测试", "现在插播一段广告", "我叫什么", "退出，退出。"}
	var turns [][]voiceMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			if len(transcripts) == 0 {
				t.Error("an ended session must not listen again")
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"text": transcripts[0]})
			transcripts = transcripts[1:]
		case "/v1/chat/completions":
			var request struct{ Messages []voiceMessage }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			turns = append(turns, request.Messages)
			if request.Messages[len(request.Messages)-1].Content == "现在插播一段广告" {
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": voiceMessage{Content: `{"action":"ignore"}`}}}})
				return
			}
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"好的，测试。"}}]}`)
		}
	}))
	defer server.Close()
	p, err := openPlatform(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	input := settingsInput(p.snapshot().Settings)
	input.ASR = ServiceInput{Provider: "sensevoice", Endpoint: server.URL + "/v1"}
	input.LLM = ServiceInput{Provider: "custom", Endpoint: server.URL + "/v1", Model: "fixture"}
	if err := p.saveSettings(input); err != nil {
		t.Fatal(err)
	}
	cues, spoke, following := 0, 0, 0
	var originalDeadline time.Time
	capture := func(context.Context, func([]byte) error) ([]byte, error) { return fixtureWAV(), nil }
	v := &voiceRuntime{
		playPCM: func(_ context.Context, src io.Reader) error {
			cues++
			clip, _ := io.ReadAll(src)
			if !bytes.Equal(clip, wakeTone) {
				t.Fatal("unexpected cue")
			}
			return nil
		},
		speak: func(context.Context, string) error { spoke++; return nil },
		follow: func(ctx context.Context, emit func([]byte) error) ([]byte, error) {
			following++
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("follow-up did not have a deadline")
			}
			if following == 1 {
				originalDeadline = deadline
			} else if following == 2 && !deadline.Equal(originalDeadline) {
				t.Error("ignored audio extended the follow-up window")
			}
			return capture(ctx, emit)
		},
	}
	p.runDeviceWake(context.Background(), v, capture, nil)
	if cues != 1 || spoke != 2 || following != 3 || len(turns) != 3 || len(turns[2]) != 4 ||
		!strings.Contains(turns[2][0].Content, followupInstructions) || turns[2][1].Content != "我叫测试" ||
		turns[2][2].Role != "assistant" || turns[2][3].Content != "我叫什么" {
		t.Fatalf("unexpected dialogue: cues=%d replies=%d follow-ups=%d history=%v", cues, spoke, following, turns)
	}
	if v.last.Stage != "conversation_ended" {
		t.Fatal("session did not stop on command")
	}
	p.runDeviceWake(context.Background(), v, capture, nil)
	if cues != 1 {
		t.Fatal("an immediate wake bypassed the exit cooldown")
	}
}
