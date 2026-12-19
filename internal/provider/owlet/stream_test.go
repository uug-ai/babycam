package owlet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/uug-ai/babycam/internal/live"
	"github.com/uug-ai/babycam/internal/tutk"
)

// fakeCam is a camera's TUTK connection.
type fakeCam struct {
	mu      sync.Mutex
	ioctls  []uint32
	frames  chan *tutk.Packet
	closed  bool
	login   error
	gotDial struct {
		host, uid, authKey, password string
		port                         int
	}
}

func (c *fakeCam) AVClientStart(time.Duration) error { return c.login }
func (c *fakeCam) WriteIOCtrl(t uint32, _ []byte) error {
	c.mu.Lock()
	c.ioctls = append(c.ioctls, t)
	c.mu.Unlock()
	return nil
}
func (c *fakeCam) AVRecvFrameData() (*tutk.Packet, error) {
	p, ok := <-c.frames
	if !ok {
		return nil, io.EOF
	}
	return p, nil
}
func (c *fakeCam) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.frames)
	}
	return nil
}

func (c *fakeCam) dial(host string, port int, uid, authKey, password string, _ tutk.Options) (avConn, error) {
	c.gotDial.host, c.gotDial.port, c.gotDial.uid, c.gotDial.authKey, c.gotDial.password = host, port, uid, authKey, password
	return c, nil
}

func keys(context.Context) (CameraKeys, error) {
	return CameraKeys{UID: "UID1", AuthKey: "ak", Password: "pw"}, nil
}

func TestOpenerStreamsVideoAndEvents(t *testing.T) {
	cam := &fakeCam{frames: make(chan *tutk.Packet, 16)}
	o := &Opener{Keys: keys, Host: "192.168.1.40", Port: DefaultPort, dial: cam.dial}
	var track live.Track
	gotTrack := make(chan struct{})
	var events []live.Event
	var evMu sync.Mutex
	up, err := o.Open(context.Background(), func(tr live.Track) { track = tr; close(gotTrack) }, slog.New(slog.DiscardHandler),
		live.Options{OnEvent: func(ev live.Event) { evMu.Lock(); events = append(events, ev); evMu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	<-gotTrack
	if cam.gotDial.host != "192.168.1.40" || cam.gotDial.port != DefaultPort || cam.gotDial.uid != "UID1" || cam.gotDial.authKey != "ak" || cam.gotDial.password != "pw" {
		t.Fatalf("dial %+v", cam.gotDial)
	}

	now := time.Now()
	idr := []byte{0, 0, 0, 1, 0x67, 0x64, 0, 0x1f, 0, 0, 0, 1, 0x68, 0xee, 0, 0, 0, 1, 0x65, 0x88}
	cam.frames <- &tutk.Packet{Channel: tutk.ChannelAudio, Codec: tutk.CodecAACRaw, Time: now, Payload: []byte{1}}
	cam.frames <- &tutk.Packet{Channel: tutk.ChannelIVideo, Codec: tutk.CodecH264, Time: now, Payload: idr, IsKeyframe: true, Flags: tutk.FlagKeyframe | tutk.FlagMotion}
	cam.frames <- &tutk.Packet{Channel: tutk.ChannelPVideo, Codec: tutk.CodecH264, Time: now.Add(eventRepeat / 2), Payload: []byte{0, 0, 0, 1, 0x41, 1}, Flags: tutk.FlagMotion | tutk.FlagSound}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := up.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	if track.Kind != "video" || track.Codec != "video/H264" {
		t.Fatalf("track %+v", track)
	}
	first, err := track.Reader.ReadRTP()
	if err != nil || first.SSRC != track.SSRC {
		t.Fatalf("%+v %v", first, err)
	}
	// The IDR access unit arrives as a STAP-A or single NALs: a keyframe.
	if nal := first.Payload[0] & 0x1f; nal != 24 && nal != 7 {
		t.Fatalf("first packet NAL type %d", nal)
	}
	deadline := time.After(time.Second)
	for {
		evMu.Lock()
		n := len(events)
		evMu.Unlock()
		if n == 2 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("events %+v", events)
		case <-time.After(10 * time.Millisecond):
		}
	}
	evMu.Lock()
	// Motion once (repeated only after eventRepeat), then sound.
	if events[0].Kind != live.EventMotion || events[1].Kind != live.EventSound {
		t.Fatalf("events %+v", events)
	}
	evMu.Unlock()

	up.Close()
	cam.mu.Lock()
	defer cam.mu.Unlock()
	if len(cam.ioctls) != 2 || cam.ioctls[0] != ioTypeStart || cam.ioctls[1] != ioTypeStop || !cam.closed {
		t.Fatalf("ioctls %x closed %t", cam.ioctls, cam.closed)
	}
}

func TestOpenerRefusesWhenCameraUnreachable(t *testing.T) {
	cam := &fakeCam{frames: make(chan *tutk.Packet), login: errors.New("timeout")}
	o := &Opener{Keys: keys, dial: cam.dial}
	_, err := o.Open(context.Background(), func(live.Track) {}, slog.New(slog.DiscardHandler), live.Options{})
	if !live.Refused(err) {
		t.Fatalf("want a refusal, got %v", err)
	}
}

func TestStreamFailsWhenVideoStops(t *testing.T) {
	old := stallTimeout
	stallTimeout = 50 * time.Millisecond
	defer func() { stallTimeout = old }()
	cam := &fakeCam{frames: make(chan *tutk.Packet)}
	o := &Opener{Keys: keys, dial: cam.dial}
	up, err := o.Open(context.Background(), func(live.Track) {}, slog.New(slog.DiscardHandler), live.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	select {
	case err := <-up.Failed():
		if err == nil {
			t.Fatal("nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not fail")
	}
}

func TestOpenerFallsBackToBroadcast(t *testing.T) {
	cam := &fakeCam{frames: make(chan *tutk.Packet)}
	var hosts []string
	o := &Opener{Keys: keys, Resolve: func() string { return "192.168.1.40" }, dial: func(host string, port int, uid, authKey, password string, opts tutk.Options) (avConn, error) {
		hosts = append(hosts, host)
		if host != "" {
			return nil, errors.New("discovery timeout")
		}
		return cam.dial(host, port, uid, authKey, password, opts)
	}}
	up, err := o.Open(context.Background(), func(live.Track) {}, slog.New(slog.DiscardHandler), live.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	if len(hosts) != 2 || hosts[0] != "192.168.1.40" || hosts[1] != "" {
		t.Fatalf("dialed %q", hosts)
	}
}
