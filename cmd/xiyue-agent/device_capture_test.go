package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPrivateSocketRecoversAfterUncleanShutdown(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "xiyue-wake-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "wake.sock")
	before, err := openPrivateSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	if duplicate, err := openPrivateSocket(path); err == nil {
		_ = duplicate.Close()
		t.Fatal("a second listener replaced the active socket")
	}
	before.SetUnlinkOnClose(false)
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := openPrivateSocket(path)
	if err != nil {
		t.Fatalf("restart with a leftover socket: %v", err)
	}
	defer after.Close()
	client, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("recovered socket does not accept connections: %v", err)
	}
	_ = client.Close()
	occupied := filepath.Join(filepath.Dir(path), "not-a-socket")
	if err := os.WriteFile(occupied, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if listener, err := openPrivateSocket(occupied); err == nil {
		_ = listener.Close()
		t.Fatal("replaced a regular file")
	}
	if saved, err := os.ReadFile(occupied); err != nil || string(saved) != "keep" {
		t.Fatalf("regular file changed: %q, %v", saved, err)
	}
}

func TestWakeKeywordsKeepExplicitThresholdAndAddLocalExit(t *testing.T) {
	source := filepath.Join(t.TempDir(), "keywords.txt")
	const raw = "n ǐ h ǎo x ǐ y uè #0.20 @你好喜悦\nn í h ǎo x ǐ y uè #0.55 @你好喜悦\nt íng zh ǐ #0.16 @停止\n"
	if err := os.WriteFile(source, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := prepareWakeKeywords(source)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(path)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(raw, "#0.20", "#0.35", 1) + "t uì ch ū #0.35 @退出\n"
	if string(data) != want {
		t.Fatalf("keywords: %s", data)
	}
	labels, err := wakeKeywordLabels(path)
	if err != nil || len(labels) != 1 || !labels["你好喜悦"] {
		t.Fatalf("wake options: %v %v", labels, err)
	}
}

func TestLocalExitCancelsSessionWhileMicrophoneIsWaiting(t *testing.T) {
	p, err := openPlatform(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	input := settingsInput(p.snapshot().Settings)
	input.ASR = ServiceInput{Provider: "sensevoice", Endpoint: "http://127.0.0.1:8765"}
	if err = p.saveSettings(input); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	captureStarted, sessionEnded := make(chan struct{}), make(chan struct{})
	capture := func(ctx context.Context, _ func([]byte) error) ([]byte, error) {
		close(captureStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	v := &voiceRuntime{}
	go func() {
		p.runDeviceWake(ctx, v, capture, nil)
		close(sessionEnded)
	}()
	select {
	case <-captureStarted:
	case <-ctx.Done():
		t.Fatal("capture did not start")
	}
	if !v.exitConversation() {
		t.Fatal("local exit did not find an active session")
	}
	select {
	case <-sessionEnded:
	case <-ctx.Done():
		t.Fatal("capture was not cancelled")
	}
	if v.active || v.conversing || v.conversationCancel != nil {
		t.Fatal("the exit left a session active")
	}
}

func TestOH2PCaptureEndsOnSilenceAndExcludesPlaybackReference(t *testing.T) {
	raw := make([]byte, 60*captureFrameSamples*16)
	for n := 0; n < 60*captureFrameSamples; n++ {
		binary.LittleEndian.PutUint32(raw[n*16+12:], 2_000_000_000)
	}
	if _, err := readOH2PClip(bytes.NewReader(raw), 1_100_000, captureLimitFrames, nil); err == nil {
		t.Fatal("playback reference was incorrectly treated as speech")
	}
	for n := 10 * captureFrameSamples; n < 20*captureFrameSamples; n++ {
		binary.LittleEndian.PutUint32(raw[n*16:], 2_000_000)
	}
	wav, err := readOH2PClip(bytes.NewReader(raw), 1_100_000, captureLimitFrames, nil)
	if err != nil || !validVoiceWAV(wav) {
		t.Fatalf("capture failed: %v", err)
	}
	const audibleFrames = 10
	const retainedPreroll = 9
	if samples := (len(wav) - 44) / 2; samples != (retainedPreroll+audibleFrames+28)*captureFrameSamples {
		t.Fatalf("expected bounded pre-roll and silence cutoff, got %d samples", samples)
	}
	if n := binary.LittleEndian.Uint16(wav[44+retainedPreroll*captureFrameSamples*2:]); n != 24000 {
		t.Fatalf("wrong channel or normalization: %d", n)
	}
	if _, err := readOH2PClip(strings.NewReader("truncated"), 1_100_000, captureLimitFrames, nil); err == nil {
		t.Fatal("truncated native audio must fail")
	}
	reader := bytes.NewReader(raw)
	var pcm []byte
	firstFrame := 0
	wav, err = readOH2PClip(reader, 1_100_000, captureLimitFrames, func(chunk []byte) error {
		if len(pcm) == 0 {
			firstFrame = (len(raw) - reader.Len()) / (captureFrameSamples * 16)
		}
		pcm = append(pcm, chunk...)
		return nil
	})
	if err != nil || wav != nil || firstFrame != 18 || len(pcm) != (retainedPreroll+audibleFrames+28)*captureFrameSamples*2 {
		t.Fatalf("unexpected streaming capture: first frame %d, PCM bytes %d, error %v", firstFrame, len(pcm), err)
	}
	if n := binary.LittleEndian.Uint16(pcm[retainedPreroll*captureFrameSamples*2:]); n != 2_000_000>>9 {
		t.Fatalf("wrong stream channel or gain: %d", n)
	}
}

func TestDeviceWakeRoutesCountdownLocally(t *testing.T) {
	dir := t.TempDir()
	detector := filepath.Join(dir, "detector")
	if err := os.WriteFile(detector, []byte("#!/bin/sh\nprintf '%s\\n' 'app components started' 'gate armed: local_kws: unrelated' 'gate armed: local_kws: 你好喜悦'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	asr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			t.Errorf("unexpected recognition path %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"text":"你好喜悦，倒计时一秒钟。"}`)
	}))
	defer asr.Close()
	p, err := openPlatform(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	input := settingsInput(p.snapshot().Settings)
	input.WakeWord = "你好喜悦"
	input.ASR = ServiceInput{Provider: "sensevoice", Endpoint: asr.URL + "/v1"}
	if err := p.saveSettings(input); err != nil {
		t.Fatal(err)
	}
	spoken := make(chan string, 2)
	v := &voiceRuntime{speak: func(_ context.Context, text string) error {
		spoken <- text
		return nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	p.runWakeDetector(ctx, detector, "unused-keyword-file", v, func(context.Context, func([]byte) error) ([]byte, error) {
		return fixtureWAV(), nil
	}, nil)
	select {
	case answer := <-spoken:
		if answer != "好的，已设定一秒钟。" {
			t.Fatal("did not confirm a local countdown")
		}
	case <-ctx.Done():
		t.Fatal("wake event did not complete a voice turn")
	}
	state := p.snapshot()
	if len(p.activity.recent()) != 0 || len(state.Schedules) != 1 || state.Schedules[0].AbilityID != quickTimer.ID {
		t.Fatal("countdown must schedule locally without a model call")
	}
}
