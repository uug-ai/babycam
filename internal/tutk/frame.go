// Frame reassembly for TUTK AV streams, after go2rtc's pkg/tutk/frame.go
// (Copyright (c) 2022 Alexey Khit, MIT License: see LICENSE.go2rtc), rewritten
// for cameras whose frame info is not Wyze's 40 bytes.

package tutk

import (
	"encoding/binary"
	"sync"
	"time"
)

// AV frame packet types (the second byte of an AV data packet). Start and
// extended packets carry a 36-byte header, the others 28 bytes. The last
// packet of a frame ends with the frame info.
const (
	FrameTypeStart     uint8 = 0x08
	FrameTypeStartAlt  uint8 = 0x09
	FrameTypeCont      uint8 = 0x00
	FrameTypeContAlt   uint8 = 0x04
	FrameTypeEndSingle uint8 = 0x01
	FrameTypeEndMulti  uint8 = 0x05
	FrameTypeEndExt    uint8 = 0x0d
)

// AV channels (the first byte of an AV data packet).
const (
	ChannelIVideo uint8 = 0x05
	ChannelAudio  uint8 = 0x03
	ChannelPVideo uint8 = 0x07
)

// Frame info flags. Bit 0 marks a keyframe on every TUTK camera; Owlet
// cameras also flag motion, alarms and sound in the video frames' info.
const (
	FlagKeyframe uint8 = 1 << 0
	FlagMotion   uint8 = 1 << 1
	FlagAlarm    uint8 = 1 << 2
	FlagSound    uint8 = 1 << 3
)

// frameInfoSizes are the frame info sizes seen on TUTK cameras: the classic
// FRAMEINFO_t is 16 bytes, vendors extend it (Wyze uses 40). Owlet's size is
// not documented, so the handler learns it from the stream.
var frameInfoSizes = []int{40, 36, 32, 28, 24, 20, 16}

// learnFrames is how many frames in a row must agree on a frame info size.
const learnFrames = 5

// Packet is a complete audio or video frame.
type Packet struct {
	Channel uint8
	Codec   byte
	// Time is when the frame's last packet arrived. Camera timestamps are
	// not used: their unit differs between vendors.
	Time       time.Time
	Payload    []byte // H.264/H.265 Annex B for video
	IsKeyframe bool
	FrameNo    uint32
	Flags      uint8
	// Info is the frame info as the camera sent it (vendor-specific
	// fields after the first 16 bytes).
	Info []byte
}

// PacketHeader is the header of one AV data packet.
type PacketHeader struct {
	Channel    byte
	FrameType  byte
	HeaderSize int
	FrameNo    uint32
	PktTotal   uint16
	// Index is the packet's index in its frame, or, on the packet that
	// carries the frame info, the frame info size (Wyze: 0x28): see Marker.
	Index uint16
}

// ParsePacketHeader reads an AV data packet's header (layout as in go2rtc's
// pkg/tutk).
func ParsePacketHeader(data []byte) *PacketHeader {
	if len(data) < 28 {
		return nil
	}
	hdr := &PacketHeader{Channel: data[0], FrameType: data[1], HeaderSize: 28}
	switch hdr.FrameType {
	case FrameTypeStart, FrameTypeStartAlt, FrameTypeEndExt:
		hdr.HeaderSize = 36
	}
	if len(data) < hdr.HeaderSize {
		return nil
	}
	if hdr.HeaderSize == 28 {
		hdr.PktTotal = binary.LittleEndian.Uint16(data[12:])
		hdr.Index = binary.LittleEndian.Uint16(data[14:])
		hdr.FrameNo = binary.LittleEndian.Uint32(data[24:])
	} else {
		hdr.PktTotal = binary.LittleEndian.Uint16(data[20:])
		hdr.Index = binary.LittleEndian.Uint16(data[22:])
		hdr.FrameNo = binary.LittleEndian.Uint32(data[32:])
	}
	return hdr
}

// infoMarker returns the frame info size the last packet of a frame
// announces in place of its index (TUTK puts the size there), or 0.
func infoMarker(hdr *PacketHeader) int {
	if !endsFrame(hdr) || hdr.PktTotal == 0 || hdr.Index == hdr.PktTotal-1 {
		return 0
	}
	if n := int(hdr.Index); n >= 16 && n <= 64 && n%4 == 0 {
		return n
	}
	return 0
}

// endsFrame tells whether the packet carries the frame info at its end.
func endsFrame(hdr *PacketHeader) bool {
	switch hdr.FrameType {
	case FrameTypeEndSingle, FrameTypeEndMulti, FrameTypeEndExt:
		return true
	case FrameTypeStartAlt:
		return hdr.PktTotal == 1
	}
	return false
}

// FrameHandler reassembles AV data packets into frames.
type FrameHandler struct {
	// InfoSize forces the frame info size; zero learns it.
	InfoSize int
	// OnInfoSize is called once the frame info size is learned.
	OnInfoSize func(size int)

	video   map[byte]*assembly
	learned int
	streak  int
	last    int

	output  chan *Packet
	closed  bool
	closeMu sync.Mutex
	now     func() time.Time
}

type assembly struct {
	frameNo uint32
	total   uint16
	next    uint16
	data    []byte
	started bool
}

// NewFrameHandler returns a handler; verbose is kept for the go2rtc call
// sites and unused.
func NewFrameHandler(verbose bool) *FrameHandler {
	return &FrameHandler{
		video:  map[byte]*assembly{},
		output: make(chan *Packet, 128),
		now:    time.Now,
	}
}

// Recv delivers the complete frames.
func (h *FrameHandler) Recv() <-chan *Packet { return h.output }

// Close ends Recv.
func (h *FrameHandler) Close() {
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	if !h.closed {
		h.closed = true
		close(h.output)
	}
}

// Handle takes one AV data packet.
func (h *FrameHandler) Handle(data []byte) {
	hdr := ParsePacketHeader(data)
	if hdr == nil {
		return
	}
	body := data[hdr.HeaderSize:]
	switch hdr.Channel {
	case ChannelIVideo, ChannelPVideo:
		h.handleVideo(hdr, body)
	case ChannelAudio:
		h.handleAudio(hdr, body)
	}
}

func (h *FrameHandler) handleVideo(hdr *PacketHeader, body []byte) {
	a := h.video[hdr.Channel]
	if a == nil {
		a = &assembly{}
		h.video[hdr.Channel] = a
	}
	if !a.started || hdr.FrameNo != a.frameNo {
		*a = assembly{frameNo: hdr.FrameNo, total: hdr.PktTotal, data: a.data[:0], started: true}
	}
	marker := infoMarker(hdr)
	idx := hdr.Index
	if marker > 0 {
		idx = hdr.PktTotal - 1
	}
	if idx != a.next {
		// A lost packet: drop the frame.
		a.started = false
		return
	}
	a.next++
	if !endsFrame(hdr) || a.next != a.total {
		a.data = append(a.data, body...)
		return
	}
	size := h.infoSize(body, len(a.data), marker)
	a.started = false
	if size == 0 || len(body) < size {
		return
	}
	payload := append(append([]byte{}, a.data...), body[:len(body)-size]...)
	info := append([]byte{}, body[len(body)-size:]...)
	if len(payload) == 0 {
		return
	}
	flags := info[2]
	h.queue(&Packet{
		Channel:    hdr.Channel,
		Codec:      info[0],
		Time:       h.now(),
		Payload:    payload,
		IsKeyframe: flags&FlagKeyframe != 0 || HasKeyframeNAL(payload),
		FrameNo:    hdr.FrameNo,
		Flags:      flags,
		Info:       info,
	})
}

func (h *FrameHandler) handleAudio(hdr *PacketHeader, body []byte) {
	if !endsFrame(hdr) || hdr.PktTotal != 1 {
		return // audio frames fit one packet
	}
	size := h.learned
	if h.InfoSize > 0 {
		size = h.InfoSize
	}
	if size == 0 {
		size = 16 // audio frame info is the classic struct on most cameras
	}
	if len(body) <= size || !IsAudioCodec(body[len(body)-size]) {
		return
	}
	info := append([]byte{}, body[len(body)-size:]...)
	h.queue(&Packet{
		Channel: ChannelAudio, Codec: info[0], Time: h.now(),
		Payload: append([]byte{}, body[:len(body)-size]...),
		FrameNo: hdr.FrameNo, Flags: info[2], Info: info,
	})
}

// infoSize returns the frame info size of a video frame's last packet: the
// configured one, the learned one, or, while learning, the size the packet
// announces (or, without one, whose codec byte is a video codec), once
// learnFrames frames in a row agree. Frames are dropped while it is not
// known.
func (h *FrameHandler) infoSize(last []byte, before, marker int) int {
	if h.InfoSize > 0 {
		return h.InfoSize
	}
	if h.learned > 0 {
		return h.learned
	}
	size := 0
	if marker > 0 && len(last) >= marker && IsVideoCodec(last[len(last)-marker]) {
		size = marker
	} else {
		size = guessInfoSize(last, before)
	}
	if size == 0 {
		h.streak = 0
		return 0
	}
	if size == h.last {
		h.streak++
	} else {
		h.last, h.streak = size, 1
	}
	if h.streak >= learnFrames {
		h.learned = size
		if h.OnInfoSize != nil {
			h.OnInfoSize(size)
		}
		return size
	}
	return 0
}

// guessInfoSize finds the frame info at the end of a video frame's last
// packet: its first byte is the video codec and the second zero. With a
// Wyze-style 40-byte info the payload size at offset 16 must match too.
func guessInfoSize(last []byte, before int) int {
	for _, size := range frameInfoSizes {
		if len(last) < size {
			continue
		}
		info := last[len(last)-size:]
		if !IsVideoCodec(info[0]) || info[1] != 0 {
			continue
		}
		if size == 40 {
			payload := before + len(last) - size
			if int(binary.LittleEndian.Uint32(info[16:])) != payload {
				continue
			}
		}
		return size
	}
	return 0
}

func (h *FrameHandler) queue(pkt *Packet) {
	h.closeMu.Lock()
	defer h.closeMu.Unlock()
	if h.closed {
		return
	}
	select {
	case h.output <- pkt:
	default:
		// The reader fell behind: drop the oldest frame.
		select {
		case <-h.output:
		default:
		}
		select {
		case h.output <- pkt:
		default:
		}
	}
}

// HasKeyframeNAL tells whether an Annex B H.264 access unit holds an SPS or
// an IDR slice.
func HasKeyframeNAL(au []byte) bool {
	for i := 0; i+3 < len(au); i++ {
		if au[i] != 0 || au[i+1] != 0 {
			continue
		}
		var nal byte
		switch {
		case au[i+2] == 1:
			nal = au[i+3]
		case au[i+2] == 0 && i+4 < len(au) && au[i+3] == 1:
			nal = au[i+4]
		default:
			continue
		}
		if t := nal & 0x1f; t == 5 || t == 7 {
			return true
		}
	}
	return false
}

// GenSessionID returns a random-enough 8-byte session id.
func GenSessionID() []byte {
	b := make([]byte, 8)
	binary.LittleEndian.PutUint64(b, uint64(time.Now().UnixNano()))
	return b
}
