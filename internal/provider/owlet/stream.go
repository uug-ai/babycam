package owlet

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/uug-ai/babycam/internal/live"
	"github.com/uug-ai/babycam/internal/tutk"
)

// IO control types of the Owlet camera (standard TUTK values, as the Owlet
// app sends them).
const (
	ioTypeStart uint32 = 0x01FF // IOTYPE_USER_IPCAM_START: start the video
	ioTypeStop  uint32 = 0x02FF // IOTYPE_USER_IPCAM_STOP
)

// Stream timing.
var (
	loginTimeout = 10 * time.Second
	// stallTimeout fails a stream that stopped sending video.
	stallTimeout = 20 * time.Second
	// eventRepeat is how often an ongoing motion or sound is reported again, so
	// short event clips keep going while it lasts.
	eventRepeat = time.Second
)

// dialer connects to a camera; tests replace it.
type dialer func(host string, port int, uid, authKey, password string, opts tutk.Options) (avConn, error)

// avConn is what a stream needs from a TUTK connection (*tutk.DTLSConn).
type avConn interface {
	AVClientStart(timeout time.Duration) error
	WriteIOCtrl(ioType uint32, payload []byte) error
	AVRecvFrameData() (*tutk.Packet, error)
	Close() error
}

func dialTUTK(host string, port int, uid, authKey, password string, opts tutk.Options) (avConn, error) {
	conn, err := tutk.DialDTLS(host, port, uid, authKey, password, opts)
	if err != nil {
		// A nil *DTLSConn in a non-nil interface would crash Close.
		return nil, err
	}
	return conn, nil
}

// Opener opens an Owlet camera's live stream (live.Opener): it fetches the
// camera's Kalay keys, connects to the camera on the LAN, logs in to its AV
// channel and starts the video.
type Opener struct {
	Keys          func(ctx context.Context) (CameraKeys, error)
	Host          string        // LAN IP; empty: broadcast discovery
	Resolve       func() string // if set, looked up at each Open instead of Host
	Port          int
	FrameInfoSize int
	Verbose       bool

	dial dialer // nil: dialTUTK
}

// Open implements live.Opener.
func (o *Opener) Open(ctx context.Context, onTrack func(live.Track), log *slog.Logger, opts live.Options) (live.Upstream, error) {
	keys, err := o.Keys(ctx)
	if err != nil {
		// Refused so a pinned relay backs off rather than asking the
		// unofficial API again every few seconds.
		return nil, fmt.Errorf("camera keys: %w: %w", live.ErrRefused, err)
	}
	dial := o.dial
	if dial == nil {
		dial = dialTUTK
	}
	host := o.Host
	if o.Resolve != nil {
		host = o.Resolve() // follows a camera that changed IP
	}
	type result struct {
		conn avConn
		err  error
	}
	done := make(chan result, 1)
	dialOpts := tutk.Options{
		Verbose:       o.Verbose,
		FrameInfoSize: o.FrameInfoSize,
		OnFrameInfoSize: func(size int) {
			log.Info("learned the camera's frame info size", "bytes", size)
		},
	}
	go func() {
		conn, err := dial(host, o.Port, keys.UID, keys.AuthKey, keys.Password, dialOpts)
		if err != nil && host != "" && o.Resolve != nil {
			// The account's LAN IP may be stale (DHCP): look for the
			// camera by broadcast instead.
			log.Debug("camera not found at its last known IP, trying LAN broadcast", "host", host, "error", err)
			host = ""
			conn, err = dial(host, o.Port, keys.UID, keys.AuthKey, keys.Password, dialOpts)
		}
		if err == nil {
			if err = conn.AVClientStart(loginTimeout); err != nil {
				conn.Close()
				err = fmt.Errorf("AV login: %w", err)
			}
		}
		done <- result{conn, err}
	}()
	var conn avConn
	select {
	case r := <-done:
		if r.err != nil {
			where := host
			if where == "" {
				where = "LAN broadcast"
			}
			// Unreachable, or busy with the Owlet app: back off.
			return nil, fmt.Errorf("%w: connect to the camera (%s): %v", live.ErrRefused, where, r.err)
		}
		conn = r.conn
	case <-ctx.Done():
		go func() {
			if r := <-done; r.conn != nil {
				r.conn.Close()
			}
		}()
		return nil, ctx.Err()
	}
	// SMsgAVIoctrlAVStream: the AV channel (0) and 4 reserved bytes.
	if err := conn.WriteIOCtrl(ioTypeStart, make([]byte, 8)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("start video: %w", err)
	}
	s := &stream{
		conn: conn, log: log, onEvent: opts.OnEvent,
		track:     live.NewFrameTrack(rand.Uint32()),
		connected: make(chan struct{}), failed: make(chan error, 1), done: make(chan struct{}),
		lastEvent: map[string]time.Time{},
	}
	onTrack(s.track.Track())
	go s.read()
	go s.watchdog()
	return s, nil
}

// stream is an open Owlet camera stream (live.Upstream).
type stream struct {
	conn    avConn
	log     *slog.Logger
	onEvent func(live.Event)
	track   *live.FrameTrack

	connected chan struct{}
	failed    chan error
	done      chan struct{}
	once      sync.Once
	closeOnce sync.Once

	mu        sync.Mutex
	lastFrame time.Time
	lastEvent map[string]time.Time
	h265      bool
}

// read takes the camera's frames until the stream closes.
func (s *stream) read() {
	defer s.track.Close()
	for {
		pkt, err := s.conn.AVRecvFrameData()
		if err != nil {
			s.fail(fmt.Errorf("camera stream: %w", err))
			return
		}
		if pkt.Channel == tutk.ChannelAudio {
			continue // AAC: not relayed yet
		}
		s.events(pkt)
		switch pkt.Codec {
		case tutk.CodecH264:
		case tutk.CodecH265:
			s.mu.Lock()
			first := !s.h265
			s.h265 = true
			s.mu.Unlock()
			if first {
				s.fail(errors.New("the camera sends H.265, which the live view cannot relay yet"))
			}
			continue
		default:
			continue
		}
		s.mu.Lock()
		s.lastFrame = pkt.Time
		s.mu.Unlock()
		if pkt.IsKeyframe {
			s.once.Do(func() { close(s.connected) })
		}
		s.track.WriteFrame(pkt.Payload, pkt.Time)
	}
}

// events reports the motion and sound the camera flags in its video frame
// info (Owlet: bit 1 motion, bit 2 alarm, bit 3 sound), at most every
// eventRepeat while they go on.
func (s *stream) events(pkt *tutk.Packet) {
	if s.onEvent == nil || pkt.Channel == tutk.ChannelAudio {
		return
	}
	for flag, kind := range map[uint8]string{tutk.FlagMotion: live.EventMotion, tutk.FlagSound: live.EventSound, tutk.FlagAlarm: live.EventAlarm} {
		if pkt.Flags&flag == 0 {
			continue
		}
		s.mu.Lock()
		last := s.lastEvent[kind]
		report := pkt.Time.Sub(last) >= eventRepeat
		if report {
			s.lastEvent[kind] = pkt.Time
		}
		s.mu.Unlock()
		if report {
			s.onEvent(live.Event{Kind: kind, Time: pkt.Time})
		}
	}
}

// watchdog fails a stream whose video stopped.
func (s *stream) watchdog() {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	started := time.Now()
	for {
		select {
		case <-s.done:
			return
		case <-tick.C:
		}
		s.mu.Lock()
		last := s.lastFrame
		s.mu.Unlock()
		if last.IsZero() {
			last = started
		}
		if time.Since(last) > stallTimeout {
			s.fail(fmt.Errorf("no video from the camera for %s", stallTimeout))
			return
		}
	}
}

func (s *stream) fail(err error) {
	select {
	case <-s.done:
		return
	default:
	}
	select {
	case s.failed <- err:
	default:
	}
}

// WaitConnected implements live.Upstream: video flows once the first
// keyframe arrived.
func (s *stream) WaitConnected(ctx context.Context) error {
	select {
	case <-s.connected:
		return nil
	case err := <-s.failed:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RequestKeyframe implements live.Upstream. The camera sends keyframes on
// its own schedule; TUTK has no request for one.
func (s *stream) RequestKeyframe() {}

// Failed implements live.Upstream.
func (s *stream) Failed() <-chan error { return s.failed }

// Done implements live.Upstream.
func (s *stream) Done() <-chan struct{} { return s.done }

// Close implements live.Upstream: stops the video and frees the camera's
// single session for the Owlet app.
func (s *stream) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		_ = s.conn.WriteIOCtrl(ioTypeStop, make([]byte, 8))
		_ = s.conn.Close()
	})
}
