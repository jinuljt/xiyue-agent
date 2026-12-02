package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	captureFrameSamples = 320 // 20 milliseconds at 16 kHz.
	captureLimitFrames  = 600
	followupWindow      = 9 * time.Second
	wakeCooldown        = 3 * time.Second
	localExitKeyword    = "退出"
)

var errNoSpeech = errors.New("未检测到足够的说话声")

func captureOH2P(ctx context.Context, arecord string, threshold float64, wait time.Duration, emit func([]byte) error) ([]byte, error) {
	duration := wait + 12*time.Second
	ctx, cancel := context.WithTimeout(ctx, duration+2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, arecord, "--quiet", "-D", "noop", "-t", "raw", "-f", "S32_LE", "-r", "16000", "-c", "4", "-d", strconv.Itoa(int(duration/time.Second)))
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err = cmd.Start(); err != nil {
		return nil, errors.New("无法启动音箱录音")
	}
	stopReading := context.AfterFunc(ctx, func() { _ = out.Close() })
	wav, captureErr := readOH2PClip(out, threshold, int(wait/(20*time.Millisecond)), emit)
	waitErr := cmd.Process.Kill()
	_ = cmd.Wait() // Early end-of-speech intentionally terminates arecord.
	stopReading()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if captureErr != nil {
		return nil, captureErr
	}
	if waitErr != nil && !errors.Is(waitErr, os.ErrProcessDone) {
		return nil, errors.New("音箱录音未能正常停止")
	}
	return wav, nil
}

func readOH2PClip(src io.Reader, threshold float64, waitFrames int, emit func([]byte) error) ([]byte, error) {
	var frame [captureFrameSamples * 4 * 4]byte
	// Keep up to 200 ms before speech onset, and use only the first microphone.
	audio := make([]int32, 0, captureFrameSamples*18)
	loud, quiet := 0, 0
	speechStart := -1
	for n := 0; ; n++ {
		if (speechStart < 0 && n >= waitFrames) || (speechStart >= 0 && n-speechStart >= captureLimitFrames) {
			break
		}
		if _, err := io.ReadFull(src, frame[:]); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, errors.New("音箱录音帧不完整")
		}
		if loud == 0 && len(audio) == captureFrameSamples*10 {
			copy(audio, audio[captureFrameSamples:])
			audio = audio[:len(audio)-captureFrameSamples]
		}
		var squares float64
		for i := 0; i < len(frame); i += 16 {
			sample := int32(binary.LittleEndian.Uint32(frame[i:]))
			squares += float64(sample) * float64(sample)
			audio = append(audio, sample)
		}
		if squares >= threshold*threshold*captureFrameSamples {
			loud++
			quiet = 0
		} else if loud > 0 {
			quiet++
		}
		if loud >= 8 && speechStart < 0 {
			speechStart = n
		}
		if emit != nil && loud >= 8 {
			var pcm [captureFrameSamples * 2]byte
			for offset := 0; offset < len(audio); offset += captureFrameSamples {
				samples := audio[offset:min(len(audio), offset+captureFrameSamples)]
				for i, sample := range samples {
					// Fixed gain keeps the level consistent without waiting for the clip peak.
					value := min(32767, max(-32768, sample>>9))
					binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(value)))
				}
				if err := emit(pcm[:len(samples)*2]); err != nil {
					return nil, err
				}
			}
			audio = audio[:0]
		}
		if loud >= 8 && quiet >= 28 {
			break
		}
		if loud < 8 && quiet >= 28 {
			loud, quiet = 0, 0
			audio = audio[:0]
		}
	}
	if loud < 8 {
		return nil, errNoSpeech
	}
	if emit != nil {
		return nil, nil
	}
	var peak float64
	for _, sample := range audio {
		peak = math.Max(peak, math.Abs(float64(sample)))
	}
	if peak == 0 {
		return nil, errors.New("音箱录音为空")
	}
	data := make([]byte, 44+len(audio)*2)
	copy(data[:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	copy(data[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 16000)
	binary.LittleEndian.PutUint32(data[28:], 32000)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:40], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(len(data)-44))
	for i, sample := range audio {
		binary.LittleEndian.PutUint16(data[44+i*2:], uint16(int16(math.Round(float64(sample)*24000/peak))))
	}
	return data, nil
}

func oh2pListeningLED(on bool) {
	program := "/bin/shut_led"
	if on {
		program = "/bin/show_led"
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, program, "3").Run()
}

func openPrivateSocket(path string) (*net.UnixListener, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("本机套接字必须使用绝对路径")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer directory.Close()
	info, err := directory.Stat()
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("本机套接字应位于权限为 0700 的目录")
	}
	// Serialize inspection, removal and binding among Agent processes.
	if err := syscall.Flock(int(directory.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	if err := removeStaleUnixSocket(path); err != nil {
		return nil, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

func removeStaleUnixSocket(path string) error {
	original, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if original.Mode()&os.ModeSocket == 0 {
		return errors.New("本机套接字路径已被其他文件占用")
	}
	probe, err := net.DialTimeout("unix", path, 300*time.Millisecond)
	if err == nil {
		_ = probe.Close()
		return errors.New("本机套接字仍在使用")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return err
	}
	current, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(original, current) {
		return errors.New("本机套接字已被另一个进程更换")
	}
	return os.Remove(path)
}

func (p *Platform) serveWakeSocket(ctx context.Context, listener net.Listener, v *voiceRuntime, capture voiceCapture, setLED func(bool)) {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		packet, err := bufio.NewReader(io.LimitReader(conn, 128)).ReadString('\n')
		if err == nil {
			switch strings.TrimSuffix(packet, "\n") {
			case "cancel":
				v.stopTurn()
			case "wake " + p.snapshot().Settings.WakeWord:
				go p.runDeviceWake(ctx, v, capture, setLED)
			}
		}
		_ = conn.Close()
	}
}

func (p *Platform) runDeviceWake(ctx context.Context, v *voiceRuntime, capture voiceCapture, setLED func(bool)) {
	v.mu.Lock()
	if v.conversing || v.active || time.Now().Before(v.wakeBlockedUntil) {
		v.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	v.conversing = true
	v.conversationCancel = cancel
	v.mu.Unlock()
	defer func() {
		cancel()
		v.mu.Lock()
		v.conversing = false
		v.conversationCancel = nil
		v.mu.Unlock()
	}()
	var dialogue dialogueSession
	first := true
	for ctx.Err() == nil {
		result, err := p.runSpeechTurn(ctx, v, capture, setLED, &dialogue, first)
		if result.Stage == "conversation_ended" {
			v.stopTurn()
			return
		}
		if !first && result.Stage == "background_ignored" && time.Now().Before(dialogue.followUntil) {
			continue
		}
		if err != nil || result.Stage != "completed" {
			return
		}
		if result.modelUsed {
			_ = p.change(func(s *State) error {
				if s.Settings.Revision != result.Revision || s.Settings.DeviceSetupComplete {
					return errNoVoiceChange
				}
				s.Settings.DeviceSetupComplete = true
				return nil
			})
		}
		if result.taskID != "" {
			// Preserve queued step order so the user hears a question before
			// the next capture. Bound the time spent on playback in this turn.
			playback, cancel := context.WithTimeout(ctx, 30*time.Second)
			for _, event := range p.snapshot().Events {
				if playback.Err() != nil {
					break
				}
				if event.TaskID == result.taskID && event.Delivery == "pending" {
					if err := p.deliverTaskAudio(playback, v, time.Now().UTC(), result.taskID); err != nil {
						log.Print("流程音频状态保存失败")
						break
					}
				}
			}
			cancel()
		}
		if v.follow == nil {
			return
		}
		first, capture = false, v.follow
		dialogue.followUntil = time.Now().Add(followupWindow)
	}
}

func (p *Platform) serveWakeDetector(ctx context.Context, binary, keywords string, v *voiceRuntime, capture voiceCapture, setLED func(bool)) {
	for ctx.Err() == nil {
		p.runWakeDetector(ctx, binary, keywords, v, capture, setLED)
		if ctx.Err() != nil {
			return
		}
		log.Print("本机唤醒检测器已退出，正在重试")
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (p *Platform) runWakeDetector(parent context.Context, binary, keywords string, v *voiceRuntime, capture voiceCapture, setLED func(bool)) {
	ctx, stop := context.WithCancel(parent)
	defer stop()
	cmd := exec.CommandContext(ctx, binary, "--kws-only", "--keywords-file", keywords)
	cmd.Dir = filepath.Dir(binary)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		_ = out.Close()
		return
	}
	defer v.setWakeReady(false)
	events := bufio.NewScanner(out)
	for events.Scan() {
		line := events.Text()
		if strings.Contains(line, "app components started") {
			v.setWakeReady(true)
			log.Print("喜悦 Agent 本机唤醒检测器已就绪")
		}
		if word, ok := detectedWakeWord(line); ok {
			switch word {
			case localExitKeyword:
				v.exitConversation()
			case "停止":
				v.stopPlayback()
			default:
				if word == p.snapshot().Settings.WakeWord {
					go p.runDeviceWake(parent, v, capture, setLED)
				}
			}
		}
	}
	stop()
	_ = cmd.Wait()
}

func detectedWakeWord(line string) (string, bool) {
	_, word, found := strings.Cut(line, "gate armed: local_kws: ")
	return strings.TrimSpace(word), found
}

func wakeKeywordLabels(path string) (map[string]bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	labels := map[string]bool{}
	scanner := bufio.NewScanner(io.LimitReader(file, 16<<10))
	for scanner.Scan() {
		_, label, found := strings.Cut(scanner.Text(), "@")
		if label = strings.TrimSpace(label); found && label != "" && label != "停止" && label != localExitKeyword {
			labels[label] = true
		}
	}
	return labels, scanner.Err()
}

func prepareWakeKeywords(source string) (string, error) {
	file, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var lines []string
	hasExit := false
	scanner := bufio.NewScanner(io.LimitReader(file, 16<<10))
	for scanner.Scan() {
		line := scanner.Text()
		_, label, ok := strings.Cut(line, "@")
		label = strings.TrimSpace(label)
		if ok && label != "" && label != "停止" {
			hasExit = hasExit || label == localExitKeyword
			fields := strings.Fields(line)
			hasThreshold := false
			for i, field := range fields {
				if !strings.HasPrefix(field, "#") {
					continue
				}
				threshold, err := strconv.ParseFloat(field[1:], 64)
				if err != nil || threshold < 0.35 {
					fields[i] = "#0.35"
				}
				hasThreshold = true
			}
			if !hasThreshold {
				for i, field := range fields {
					if strings.HasPrefix(field, "@") {
						fields = slices.Insert(fields, i, "#0.35")
						break
					}
				}
			}
			line = strings.Join(fields, " ")
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if !hasExit {
		lines = append(lines, "t uì ch ū #0.35 @"+localExitKeyword)
	}
	generated, err := os.CreateTemp("", "xiyue-wake-*.txt")
	if err != nil {
		return "", err
	}
	_, writeErr := io.WriteString(generated, strings.Join(lines, "\n")+"\n")
	if err = errors.Join(writeErr, generated.Close()); err != nil {
		os.Remove(generated.Name())
		return "", err
	}
	return generated.Name(), nil
}

func sendWakePacket(path, packet string) error {
	socket, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return err
	}
	defer socket.Close()
	_ = socket.SetDeadline(time.Now().Add(time.Second))
	_, err = io.WriteString(socket, packet+"\n")
	return err
}
