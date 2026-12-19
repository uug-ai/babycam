package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/h264writer"

	"github.com/uug-ai/babycam/internal/agent"
	"github.com/uug-ai/babycam/internal/config"
	"github.com/uug-ai/babycam/internal/heartbeat"
	"github.com/uug-ai/babycam/internal/hubmqtt"
	"github.com/uug-ai/babycam/internal/live"
	"github.com/uug-ai/babycam/internal/liveview"
	"github.com/uug-ai/babycam/internal/provider"
	"github.com/uug-ai/babycam/internal/record"
)

// liveTest opens a live stream to one camera, saves its video as raw H.264
// and prints what arrived. It checks the vendor side of live view.
func liveTest(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("live-test", flag.ExitOnError)
	seconds := fs.Int("seconds", 20, "how long to receive")
	_ = fs.Parse(args)
	match := strings.Join(fs.Args(), " ")

	s, err := load()
	if err != nil {
		return err
	}
	cfg, log := s.cfg, s.log
	ag := agent.New(cfg, s.source, nil, s.store, &heartbeat.Sender{}, slog.New(slog.DiscardHandler))
	cams, err := ag.LoadCameras(ctx)
	if err != nil {
		return err
	}
	var cam *agent.Camera
	var names []string
	for i, c := range cams {
		names = append(names, fmt.Sprintf("%q", c.Label))
		if cam == nil && (match == "" || strings.EqualFold(c.Label, match) || c.ID == match) {
			cam = &cams[i]
		}
	}
	if cam == nil {
		return fmt.Errorf("no camera matches %q; the account has: %s", match, strings.Join(names, ", "))
	}
	opener, err := s.source.LiveStream(ctx, cam.Provider())
	if err != nil {
		return err
	}

	dir := filepath.Join(cfg.DataDir, "live")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-%d.h264", strings.ReplaceAll(strings.ToLower(cam.Label), " ", "-"), time.Now().Unix()))
	writer, err := h264writer.New(path)
	if err != nil {
		return err
	}
	defer writer.Close()

	var videoPackets, videoBytes, audioPackets, events atomic.Int64
	var firstPacket atomic.Int64
	started := time.Now()
	onTrack := func(t live.Track) {
		log.Info("track", "kind", t.Kind, "codec", t.Codec)
		go func() {
			for {
				pkt, err := t.Reader.ReadRTP()
				if err != nil {
					return
				}
				firstPacket.CompareAndSwap(0, int64(time.Since(started)))
				if t.Kind == "video" {
					videoPackets.Add(1)
					videoBytes.Add(int64(len(pkt.Payload)))
					if strings.EqualFold(t.Codec, webrtc.MimeTypeH264) {
						_ = writer.WriteRTP(pkt)
					}
				} else {
					audioPackets.Add(1)
				}
			}
		}()
	}

	log.Info("opening live stream", "provider", s.source.Name(), "camera", cam.Label, "id", cam.ID)
	onEvent := func(ev live.Event) {
		events.Add(1)
		log.Info("camera detection", "event", ev.Kind)
	}
	session, err := opener.Open(ctx, onTrack, log, live.Options{OnEvent: onEvent})
	if err != nil {
		return err
	}
	defer session.Close()
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = session.WaitConnected(connectCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("connect to the camera: %w", err)
	}
	log.Info("connected", "after", time.Since(started).Round(time.Millisecond))

	select {
	case <-ctx.Done():
	case err := <-session.Failed():
		log.Warn("stream ended early", "error", err)
	case <-time.After(time.Duration(*seconds) * time.Second):
	}
	session.Close()

	fmt.Fprintf(os.Stderr, "video: %d RTP packets, %d KB; audio: %d RTP packets; detections: %d; first media after %s\n",
		videoPackets.Load(), videoBytes.Load()/1024, audioPackets.Load(), events.Load(), time.Duration(firstPacket.Load()).Round(time.Millisecond))
	fmt.Fprintln(os.Stderr, "saved video to", path)
	if videoPackets.Load() == 0 {
		return errors.New("no video arrived")
	}
	return nil
}

// iceServers builds the viewer-side ICE servers from the agent's STUN and
// TURN settings.
func iceServers(m config.MQTT) []webrtc.ICEServer {
	stun := m.STUNURI
	if stun == "" {
		stun = "stun:stun.l.google.com:19302"
	}
	servers := []webrtc.ICEServer{{URLs: []string{stun}}}
	if m.TURNURI != "" {
		servers = append(servers, webrtc.ICEServer{URLs: []string{m.TURNURI}, Username: m.TURNUsername, Credential: m.TURNPassword})
	}
	return servers
}

// newLiveViewService builds the service that relays and records the
// cameras' streams.
func newLiveViewService(cfg config.Config, ag *agent.Agent, source provider.Provider, log *slog.Logger) *liveview.Service {
	return &liveview.Service{
		Provider: source,
		Cameras:  ag.Cameras,
		Relay:    live.RelayConfig{ICEServers: iceServers(cfg.MQTT), ForceTURN: cfg.MQTT.ForceTURN},
		Log:      log,
		Events:   cfg.Events,
		Recording: liveview.RecordingConfig{
			Dir:         filepath.Join(cfg.DataDir, "recordings"),
			MaxDuration: cfg.MaxClip,
			EventClip:   cfg.EventClip,
			Deliver: func(ctx context.Context, cam agent.Camera, f record.File) error {
				return ag.DeliverRecording(ctx, cam, f.Path, f.Start, f.Duration)
			},
		},
	}
}

// startRecordingOnly records event clips without Hub's live view (no MQTT
// broker configured).
func startRecordingOnly(ctx context.Context, cfg config.Config, ag *agent.Agent, source provider.Provider, log *slog.Logger) func() {
	svc := newLiveViewService(cfg, ag, source, log)
	watchCtx, cancel := context.WithCancel(ctx)
	go svc.Watch(watchCtx)
	return func() {
		cancel()
		svc.Close()
	}
}

// startLiveView connects to Hub's MQTT broker and serves live view for the
// agent's cameras through the provider's streams; with BABYCAM_EVENTS it
// also keeps the streams open and records the detections.
func startLiveView(ctx context.Context, cfg config.Config, ag *agent.Agent, source provider.Provider, log *slog.Logger) (func(), error) {
	var err error
	svc := newLiveViewService(cfg, ag, source, log)
	var keys *hubmqtt.Keys
	if cfg.MQTT.Encryption {
		if keys, err = hubmqtt.ParseKeys(cfg.MQTT.EncryptionPrivateKey, cfg.MQTT.EncryptionSymmetricKey); err != nil {
			return nil, err
		}
	}
	mq, err := hubmqtt.Connect(ctx, hubmqtt.Config{
		Brokers: cfg.MQTT.URI, Username: cfg.MQTT.Username, Password: cfg.MQTT.Password,
		HubKey: cfg.Hub.PublicKey, HubPrivateKey: cfg.Hub.PrivateKey, Hide: cfg.MQTT.HubEncryption,
		Keys: keys, ClientID: cfg.DeviceKey,
	}, svc.Handle, log)
	if err != nil {
		return nil, err
	}
	svc.SetPublisher(mq)
	watchCtx, cancel := context.WithCancel(ctx)
	go svc.Watch(watchCtx)
	log.Info("live view on", "turn", cfg.MQTT.TURNURI != "", "force_turn", cfg.MQTT.ForceTURN, "end_to_end_encryption", keys != nil)
	return func() {
		cancel()
		mq.Close()
		svc.Close()
	}, nil
}
