// Package live relays a baby camera's live stream to Hub viewers. Baby
// cameras do not speak WebRTC: a provider opens the camera's own stream (an
// Upstream, opened by its Opener) and hands over the video as RTP packets;
// the relay passes them on to every Hub viewer over WebRTC and to the live
// view's recording. Providers that receive whole frames (H.264 access
// units) turn them into RTP with a FrameTrack.
package live

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

// Upstream is a camera's live stream into a relay.
type Upstream interface {
	// WaitConnected blocks until media can flow, the connection fails, or
	// ctx ends.
	WaitConnected(ctx context.Context) error
	// RequestKeyframe asks the camera for a full frame, where it can.
	RequestKeyframe()
	// Failed reports the stream's end while it was in use.
	Failed() <-chan error
	// Done is closed once the stream is closed.
	Done() <-chan struct{}
	Close()
}

// Opener opens a camera's live stream; onTrack is called for every track
// the camera sends.
type Opener interface {
	Open(ctx context.Context, onTrack func(Track), log *slog.Logger, opts Options) (Upstream, error)
}

// Options adjust a stream.
type Options struct {
	// OnEvent gets what the camera detects while it streams (motion,
	// sound), when the provider can tell.
	OnEvent func(Event)
}

// Event is something the camera detected.
type Event struct {
	Kind string // EventMotion, EventSound, ...
	Time time.Time
}

// Event kinds.
const (
	EventMotion = "motion"
	EventSound  = "sound"
	EventAlarm  = "alarm"
)

// ErrRefused marks a camera's refusal to stream for now (busy with another
// viewer, unreachable): the relay backs off instead of asking again at
// once. Providers wrap it.
var ErrRefused = errors.New("the camera refused to stream")

// Refused reports a refusal to stream.
func Refused(err error) bool { return errors.Is(err, ErrRefused) }

// RTPReader gives a track's RTP packets until the track ends (io.EOF).
type RTPReader interface {
	ReadRTP() (*rtp.Packet, error)
}

// Track is a track the camera sends.
type Track struct {
	Kind   string // audio or video
	Codec  string // MIME type, e.g. video/H264
	SSRC   uint32
	Reader RTPReader
}

// FrameTrack turns H.264 access units (Annex B) into RTP packets for a
// relay. WriteFrame never blocks: when the reader falls behind, the oldest
// packets are dropped.
type FrameTrack struct {
	ssrc      uint32
	payloader codecs.H264Payloader

	mu      sync.Mutex
	start   time.Time
	seq     uint16
	packets chan *rtp.Packet
	closed  bool
}

// NewFrameTrack returns a 90 kHz H.264 track.
func NewFrameTrack(ssrc uint32) *FrameTrack {
	return &FrameTrack{ssrc: ssrc, packets: make(chan *rtp.Packet, 2048)}
}

// Track describes the track for a relay.
func (t *FrameTrack) Track() Track {
	return Track{Kind: "video", Codec: "video/H264", SSRC: t.ssrc, Reader: t}
}

// WriteFrame packetizes one access unit taken at the given time.
func (t *FrameTrack) WriteFrame(au []byte, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || len(au) == 0 {
		return
	}
	if t.start.IsZero() {
		t.start = at
	}
	// Whole seconds and the remainder apart, so long streams don't overflow
	// int64; the RTP timestamp wraps at 32 bits as it should.
	d := at.Sub(t.start)
	ts := uint32(int64(d/time.Second)*90000 + int64(d%time.Second)*90000/int64(time.Second))
	payloads := t.payloader.Payload(rtpMTU, au)
	for i, payload := range payloads {
		p := &rtp.Packet{
			Header: rtp.Header{
				Version: 2, PayloadType: 96, SequenceNumber: t.seq, Timestamp: ts,
				SSRC: t.ssrc, Marker: i == len(payloads)-1,
			},
			Payload: payload,
		}
		t.seq++
		select {
		case t.packets <- p:
		default:
			select {
			case <-t.packets:
			default:
			}
			t.packets <- p
		}
	}
}

// rtpMTU is the largest RTP payload FrameTrack sends.
const rtpMTU = 1200

// ReadRTP implements RTPReader.
func (t *FrameTrack) ReadRTP() (*rtp.Packet, error) {
	p, ok := <-t.packets
	if !ok {
		return nil, io.EOF
	}
	return p, nil
}

// Close ends the track: ReadRTP returns io.EOF once the queue is drained.
func (t *FrameTrack) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closed {
		t.closed = true
		close(t.packets)
	}
}
