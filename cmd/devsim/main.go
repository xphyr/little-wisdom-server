// Command devsim pretends to be a Coglet / Xiaozhi device so you can test a
// server without hardware. It checks in at the OTA URL (waiting for
// approval if needed), opens a session, sends a WAV file as the user's
// speech, prints what the server sends, and saves the spoken reply.
//
//	devsim -ota http://192.168.1.10:8000/xiaozhi/ota/ -wav question.wav -out reply.wav
//	devsim -ota ... -cue "（有提醒到点了）"        # device-initiated turn
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/devsim"
)

func main() {
	var (
		otaURL   = flag.String("ota", "", "OTA URL of the server, e.g. http://host:8000/xiaozhi/ota/ (required)")
		mac      = flag.String("mac", "02:00:00:c0:91:e7", "device MAC address to present")
		clientID = flag.String("client-id", "3b0e6f8a-5c1d-4e2b-9f7a-1d2c3b4a5e6f", "firmware install UUID to present")
		board    = flag.String("board", "cognog-v3", "board type")
		wavPath  = flag.String("wav", "", "WAV file to send as the user's speech")
		outPath  = flag.String("out", "reply.wav", "where to save the server's spoken reply")
		mode     = flag.String("mode", "auto", "listening mode: auto, manual or realtime")
		wake     = flag.String("wake", "", "send this wake word (listen/detect) before speaking")
		cue      = flag.String("cue", "", "send this device cue (listen/detect) instead of speech")
		timeout  = flag.Duration("timeout", 2*time.Minute, "overall timeout")
	)
	flag.Parse()
	if *otaURL == "" || (*wavPath == "" && *cue == "") {
		fmt.Fprintln(os.Stderr, "usage: devsim -ota URL (-wav file.wav | -cue text) [flags]")
		flag.PrintDefaults()
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	if err := run(ctx, *otaURL, *mac, *clientID, *board, *wavPath, *outPath, *mode, *wake, *cue); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, otaURL, mac, clientID, board, wavPath, outPath, mode, wake, cue string) error {
	d := &devsim.Device{
		OTAURL: otaURL, MAC: mac, ClientID: clientID, Board: board, Version: "2.0.0",
		Tools: []devsim.Tool{
			{Name: "self.get_device_status", Description: "Provides the real-time status of the device (volume, battery, network).",
				Handler: func(json.RawMessage) (string, error) {
					return `{"audio_speaker":{"volume":70},"battery":{"level":90},"network":{"type":"wifi","rssi":-50}}`, nil
				}},
			{Name: "self.audio_speaker.set_volume", Description: "Set the volume of the audio speaker.",
				Schema: json.RawMessage(`{"type":"object","properties":{"volume":{"type":"integer","minimum":0,"maximum":100}},"required":["volume"]}`),
				Handler: func(a json.RawMessage) (string, error) {
					fmt.Println("  [device] set_volume", string(a))
					return "true", nil
				}},
			{Name: "self.coglet.shake_head", Description: "Call when the user asks Coglet to shake its head.",
				Handler: func(json.RawMessage) (string, error) { fmt.Println("  [device] shaking head"); return "true", nil }},
		},
	}

	var speech []int16
	if wavPath != "" {
		b, err := os.ReadFile(wavPath)
		if err != nil {
			return err
		}
		pcm, rate, err := audio.DecodeWAV(b)
		if err != nil {
			return fmt.Errorf("%s: %w", wavPath, err)
		}
		speech = audio.Resample(pcm, rate, 16000)
	}

	fmt.Println("checking in at", otaURL)
	res, err := d.CheckIn(ctx)
	if err != nil {
		return err
	}
	for res.WebSocket == nil {
		if res.Activation == nil {
			return errors.New("server sent neither a websocket section nor an activation code")
		}
		fmt.Printf("device needs approval: code %s\n  %s\nwaiting...\n", res.Activation.Code, strings.ReplaceAll(res.Activation.Message, "\n", " "))
		for {
			st, err := d.PollActivation(ctx)
			if err != nil {
				return err
			}
			if st == 200 {
				break
			}
			select {
			case <-time.After(3 * time.Second):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if res, err = d.CheckIn(ctx); err != nil {
			return err
		}
	}
	if res.ServerTime != nil {
		fmt.Printf("server time %s, utc offset %d min\n", time.UnixMilli(res.ServerTime.Timestamp).Format(time.RFC3339), res.ServerTime.TimezoneOffset)
	}
	fmt.Println("connecting to", res.WebSocket.URL)
	c, err := d.Connect(ctx, res.WebSocket.URL, res.WebSocket.Token, devsim.ConnectOptions{})
	if err != nil {
		return err
	}
	defer c.Close()
	fmt.Println("session", c.SessionID, "downlink", c.DownRate, "Hz")
	time.Sleep(500 * time.Millisecond) // let the server list our tools

	start := len(c.Events())
	switch {
	case cue != "":
		_ = c.Listen(ctx, "detect", "", cue)
		_ = c.Listen(ctx, "start", mode, "")
	default:
		if wake != "" {
			_ = c.Listen(ctx, "detect", "", wake)
		}
		_ = c.Listen(ctx, "start", mode, "")
		pad := make([]int16, 16000*3/2) // trailing silence so the server's VAD ends the utterance
		fmt.Printf("sending %.1fs of speech\n", float64(len(speech))/16000)
		if err := c.SendPCM(ctx, append(speech, pad...), true); err != nil {
			return err
		}
		if mode == "manual" {
			_ = c.Listen(ctx, "stop", "", "")
		}
	}

	if _, err := c.WaitFor(ctx, func(e devsim.Event) bool { return e.Type == "tts" && e.Str("state") == "stop" }); err != nil {
		return fmt.Errorf("waiting for the reply: %w", err)
	}
	var replyEvents []devsim.Event
	var first, last time.Time
	for _, e := range c.Events()[start:] {
		switch e.Type {
		case "audio":
			replyEvents = append(replyEvents, e)
			if first.IsZero() {
				first = e.At
			}
			last = e.At
		case "stt":
			fmt.Println("you said:     ", e.Str("text"))
		case "llm":
			fmt.Println("emotion:      ", e.Str("emotion"), e.Str("text"))
		case "tts":
			if e.Str("state") == "sentence_start" {
				fmt.Println("assistant:    ", e.Str("text"))
			}
		case "alert":
			fmt.Println("alert:        ", e.Str("status"), e.Str("message"))
		}
	}
	for _, tc := range c.ToolCalls() {
		fmt.Println("tool called:  ", tc.Name, string(tc.Args))
	}
	pcm, err := c.DecodeAudio(replyEvents)
	if err != nil {
		return fmt.Errorf("decoding reply audio: %w", err)
	}
	fmt.Printf("received %d audio frames (%.1fs of audio over %.1fs)\n", len(replyEvents),
		float64(len(pcm))/float64(c.DownRate), last.Sub(first).Seconds())
	if len(pcm) > 0 {
		if err := os.WriteFile(outPath, audio.EncodeWAV(pcm, c.DownRate), 0o644); err != nil {
			return err
		}
		fmt.Println("reply saved to", outPath)
	}
	return nil
}
