package tutk

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

// avPacket builds an AV data packet with a 28-byte header.
func avPacket(channel, frameType byte, total, index uint16, frameNo uint32, body []byte) []byte {
	b := make([]byte, 28+len(body))
	b[0], b[1] = channel, frameType
	binary.LittleEndian.PutUint16(b[12:], total)
	binary.LittleEndian.PutUint16(b[14:], index)
	binary.LittleEndian.PutUint32(b[24:], frameNo)
	copy(b[28:], body)
	return b
}

// owletInfo is a 28-byte Owlet-style frame info.
func owletInfo(flags byte) []byte {
	fi := make([]byte, 28)
	fi[0], fi[2] = CodecH264, flags
	binary.LittleEndian.PutUint32(fi[16:], 22) // room temperature
	return fi
}

func sendFrame(h *FrameHandler, frameNo uint32, au []byte, flags byte, marker bool) {
	half := len(au) / 2
	end := uint16(1)
	if marker {
		end = 28 // the frame info size in place of the index
	}
	h.Handle(avPacket(ChannelIVideo, FrameTypeCont, 2, 0, frameNo, au[:half]))
	h.Handle(avPacket(ChannelIVideo, FrameTypeEndMulti, 2, end, frameNo, append(append([]byte{}, au[half:]...), owletInfo(flags)...)))
}

func TestFrameHandlerLearnsOwletInfoSize(t *testing.T) {
	for _, marker := range []bool{false, true} {
		h := NewFrameHandler(false)
		learned := 0
		h.OnInfoSize = func(n int) { learned = n }
		now := time.Unix(100, 0)
		h.now = func() time.Time { return now }
		idr := []byte{0, 0, 0, 1, 0x67, 0x64, 0, 0, 0, 1, 0x68, 0xee, 0, 0, 0, 1, 0x65, 0x88, 0x84, 0x21}
		p := []byte{0, 0, 0, 1, 0x41, 0x9a, 0x11, 0x22, 0x33, 0x44}
		for i := uint32(0); i < learnFrames-1; i++ {
			sendFrame(h, i, p, 0, marker)
		}
		select {
		case pkt := <-h.Recv():
			t.Fatalf("marker=%t: frame delivered while learning: %+v", marker, pkt)
		default:
		}
		sendFrame(h, 10, idr, FlagKeyframe|FlagMotion|FlagSound, marker)
		if learned != 28 {
			t.Fatalf("marker=%t: learned %d, want 28", marker, learned)
		}
		pkt := <-h.Recv()
		if !bytes.Equal(pkt.Payload, idr) || !pkt.IsKeyframe || pkt.Codec != CodecH264 || pkt.FrameNo != 10 {
			t.Fatalf("marker=%t: %+v", marker, pkt)
		}
		if pkt.Flags&FlagMotion == 0 || pkt.Flags&FlagSound == 0 || len(pkt.Info) != 28 || !pkt.Time.Equal(now) {
			t.Fatalf("marker=%t: flags %x info %d", marker, pkt.Flags, len(pkt.Info))
		}
		sendFrame(h, 11, p, 0, marker)
		if pkt := <-h.Recv(); pkt.IsKeyframe || !bytes.Equal(pkt.Payload, p) {
			t.Fatalf("marker=%t: P frame %+v", marker, pkt)
		}
	}
}

func TestFrameHandlerDropsFrameWithLostPacket(t *testing.T) {
	h := NewFrameHandler(false)
	h.InfoSize = 28
	au := []byte{0, 0, 0, 1, 0x41, 1, 2, 3, 4, 5}
	// Packet 0 of frame 1 is lost: its end must not make a frame.
	h.Handle(avPacket(ChannelIVideo, FrameTypeEndMulti, 2, 1, 1, append(au, owletInfo(0)...)))
	sendFrame(h, 2, au, 0, false)
	pkt := <-h.Recv()
	if pkt.FrameNo != 2 {
		t.Fatalf("got frame %d", pkt.FrameNo)
	}
	select {
	case extra := <-h.Recv():
		t.Fatalf("unexpected frame %+v", extra)
	default:
	}
}

func TestGuessInfoSizeWyze(t *testing.T) {
	payload := bytes.Repeat([]byte{0x41}, 100)
	fi := make([]byte, 40)
	fi[0] = CodecH264
	binary.LittleEndian.PutUint32(fi[16:], 100)
	if n := guessInfoSize(append(payload, fi...), 0); n != 40 {
		t.Fatalf("got %d", n)
	}
}

func TestHasKeyframeNAL(t *testing.T) {
	if !HasKeyframeNAL([]byte{0, 0, 1, 0x65, 1}) || !HasKeyframeNAL([]byte{0, 0, 0, 1, 0x67, 1}) || HasKeyframeNAL([]byte{0, 0, 0, 1, 0x41, 1}) {
		t.Fatal("keyframe detection")
	}
}
