package live

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// hub stands in for Hub's MQTT signaling.
type hub struct {
	mu         sync.Mutex
	answers    map[string]string
	candidates map[string][]string
	got        chan struct{}
}

func newHub() *hub {
	return &hub{answers: map[string]string{}, candidates: map[string][]string{}, got: make(chan struct{}, 8)}
}

func (h *hub) SendAnswer(key, session, sdp string) error {
	h.mu.Lock()
	h.answers[session] = sdp
	h.mu.Unlock()
	h.got <- struct{}{}
	return nil
}

func (h *hub) SendCandidate(key, session, c string) error {
	h.mu.Lock()
	h.candidates[session] = append(h.candidates[session], c)
	h.mu.Unlock()
	return nil
}

// camera is a frame-based camera (like an Owlet camera over TUTK).
type camera struct {
	mu     sync.Mutex
	opens  int
	open   *upstream
	refuse error
	events []Event
}

type upstream struct {
	track     *FrameTrack
	failed    chan error
	done      chan struct{}
	once      sync.Once
	connected chan struct{}
}

func (u *upstream) WaitConnected(ctx context.Context) error {
	select {
	case <-u.connected:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (u *upstream) RequestKeyframe()      {}
func (u *upstream) Failed() <-chan error  { return u.failed }
func (u *upstream) Done() <-chan struct{} { return u.done }
func (u *upstream) Close() {
	u.once.Do(func() {
		close(u.done)
		u.track.Close()
	})
}

func (c *camera) Open(ctx context.Context, onTrack func(Track), log *slog.Logger, opts Options) (Upstream, error) {
	c.mu.Lock()
	c.opens++
	if c.refuse != nil {
		err := c.refuse
		c.mu.Unlock()
		return nil, err
	}
	u := &upstream{track: NewFrameTrack(42), failed: make(chan error, 1), done: make(chan struct{}), connected: make(chan struct{})}
	c.open = u
	events := c.events
	c.mu.Unlock()
	onTrack(u.track.Track())
	close(u.connected)
	go func() {
		idr := []byte{0, 0, 0, 1, 0x67, 0x64, 0, 0x1f, 0, 0, 0, 1, 0x68, 0xee, 0x3c, 0x80, 0, 0, 0, 1, 0x65, 0x88, 0x84, 0}
		for i := 0; ; i++ {
			select {
			case <-u.done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			u.track.WriteFrame(idr, time.Now())
			if i == 0 && opts.OnEvent != nil {
				for _, ev := range events {
					opts.OnEvent(ev)
				}
			}
		}
	}()
	return u, nil
}

func (c *camera) state() (opens int, open bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open == nil {
		return c.opens, false
	}
	select {
	case <-c.open.done:
		return c.opens, false
	default:
		return c.opens, true
	}
}

func newViewer(t *testing.T) (*webrtc.PeerConnection, string, chan string) {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan string, 1)
	pc.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if _, _, err := tr.ReadRTP(); err == nil {
			select {
			case got <- tr.Codec().MimeType:
			default:
			}
		}
	})
	offer, _ := pc.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(pc)
	_ = pc.SetLocalDescription(offer)
	<-gathered
	return pc, base64.StdEncoding.EncodeToString([]byte(pc.LocalDescription().SDP)), got
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestRelayServesViewer(t *testing.T) {
	cam := &camera{}
	h := newHub()
	r, err := NewRelay("nursery", cam, h, RelayConfig{IdleStop: 300 * time.Millisecond}, discard)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	browser, offer, gotVideo := newViewer(t)
	if err := r.HandleOffer("s1", offer); err != nil {
		t.Fatal(err)
	}
	if err := r.HandleOffer("s1", offer); err != nil { // Hub republishes
		t.Fatal(err)
	}
	<-h.got
	h.mu.Lock()
	answer, _ := base64.StdEncoding.DecodeString(h.answers["s1"])
	h.mu.Unlock()
	if err := browser.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(answer)}); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	cands := append([]string(nil), h.candidates["s1"]...)
	h.mu.Unlock()
	for _, c := range cands {
		init, _ := decodeCandidate(c)
		_ = browser.AddICECandidate(init)
	}
	select {
	case mime := <-gotVideo:
		if !strings.EqualFold(mime, webrtc.MimeTypeH264) {
			t.Fatalf("viewer got %s", mime)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("viewer received no video")
	}
	waitUntil(t, "the camera's video", r.Streaming)

	// The viewer leaves: the camera stream stops after IdleStop.
	browser.Close()
	waitUntil(t, "the camera stream to stop", func() bool { opens, open := cam.state(); return opens == 1 && !open })
}

func TestDecodeSDPAndCandidate(t *testing.T) {
	sdp := "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\n"
	once := base64.StdEncoding.EncodeToString([]byte(sdp))
	twice := base64.StdEncoding.EncodeToString([]byte(once))
	for _, in := range []string{sdp, once, twice} {
		if got, err := decodeSDP(in); err != nil || got != sdp {
			t.Fatalf("decodeSDP: %q %v", got, err)
		}
	}
	if _, err := decodeSDP("bm90IGFuIHNkcA=="); err == nil {
		t.Fatal("expected error for non-SDP")
	}
	if c, ok := decodeCandidate(`{"candidate":"candidate:1 1 udp 1 1.2.3.4 5 typ host","sdpMid":"0"}`); !ok || c.SDPMid == nil {
		t.Fatalf("json candidate %+v", c)
	}
	if _, ok := decodeCandidate(""); ok {
		t.Fatal("empty candidate")
	}
}

type sink struct{ packets chan uint32 }

func (s *sink) WriteVideoRTP(ssrc uint32, pkt *rtp.Packet) {
	select {
	case s.packets <- ssrc:
	default:
	}
}
func (s *sink) WaitingForKeyframe() bool { return false }

func TestRelayRecordsWithoutViewers(t *testing.T) {
	cam := &camera{}
	r, err := NewRelay("nursery", cam, newHub(), RelayConfig{IdleStop: 200 * time.Millisecond}, discard)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	s := &sink{packets: make(chan uint32, 16)}
	if err := r.StartRecording(s); err != nil {
		t.Fatal(err)
	}
	select {
	case ssrc := <-s.packets:
		if ssrc != 42 {
			t.Fatalf("ssrc %d", ssrc)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("recording received no video")
	}
	time.Sleep(500 * time.Millisecond)
	if _, open := cam.state(); !open {
		t.Fatal("stream stopped while recording")
	}
	r.StopRecording(s)
	waitUntil(t, "the camera stream to stop", func() bool { _, open := cam.state(); return !open })
}

func TestRelayPinKeepsStreamAndReportsEvents(t *testing.T) {
	var got atomic.Int32
	cam := &camera{events: []Event{{Kind: EventMotion, Time: time.Now()}}}
	r, err := NewRelay("nursery", cam, newHub(), RelayConfig{IdleStop: 100 * time.Millisecond,
		OnEvent: func(ev Event) {
			if ev.Kind == EventMotion {
				got.Add(1)
			}
		}}, discard)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.Pin()
	waitUntil(t, "the event", func() bool { return got.Load() == 1 })
	time.Sleep(400 * time.Millisecond)
	if _, open := cam.state(); !open {
		t.Fatal("pinned stream stopped")
	}

	// The stream drops: a pinned relay opens it again.
	cam.mu.Lock()
	cam.open.failed <- errors.New("camera went away")
	cam.mu.Unlock()
	waitUntil(t, "the stream to reopen", func() bool { opens, open := cam.state(); return opens == 2 && open })

	r.Unpin()
	waitUntil(t, "the camera stream to stop", func() bool { _, open := cam.state(); return !open })
}

func TestRelayBacksOffAfterRefusal(t *testing.T) {
	cam := &camera{refuse: errors.Join(ErrRefused, errors.New("the Owlet app is streaming"))}
	r, err := NewRelay("nursery", cam, newHub(), RelayConfig{RefusalBackoff: 400 * time.Millisecond, MaxRefusalBackoff: time.Second}, discard)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, offer, _ := newViewer(t)
	if err := r.HandleOffer("s1", offer); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the viewer to be dropped", func() bool { opens, _ := cam.state(); return opens == 1 && r.Viewers() == 0 })
	_, offer2, _ := newViewer(t)
	if err := r.HandleOffer("s2", offer2); !errors.Is(err, ErrBackingOff) {
		t.Fatalf("err %v, want ErrBackingOff", err)
	}
	if opens, _ := cam.state(); opens != 1 {
		t.Fatalf("asked the camera %d times during the backoff", opens)
	}
}
