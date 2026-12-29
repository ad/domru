package sip

import (
	"encoding/binary"
	"math"
	"sync"
)

const (
	// MinUplinkSampleRate is the minimum accepted input PCM sample rate (8 kHz).
	MinUplinkSampleRate = 8000
	// MaxUplinkSampleRate is the maximum accepted input PCM sample rate (192 kHz).
	MaxUplinkSampleRate = 192000
	// UplinkMaxFrames bounds the uplink jitter buffer (~1s at 20ms/frame);
	// overflow drops oldest frames to maintain low latency.
	UplinkMaxFrames = 50
)

// UplinkSink accepts Int16 little-endian mono PCM at 8000..192000 Hz,
// resamples seamlessly to 8000 Hz mono, encodes to G.711 (160B / 20ms frames),
// and queues frames in a bounded jitter buffer for RTP uplink transmission.
type UplinkSink struct {
	mu          sync.Mutex
	payloadType int
	silence     []byte

	// Stateful fractional box-averaging resampler (inRate >= 8000 -> 8000).
	lastRate int
	acc      float64
	weight   float64

	accum  []byte
	frames [][]byte
}

// NewUplinkSink creates an UplinkSink targeting payloadType (PayloadTypePCMU or PayloadTypePCMA).
func NewUplinkSink(payloadType int) *UplinkSink {
	if payloadType != PayloadTypePCMA {
		payloadType = PayloadTypePCMU
	}
	return &UplinkSink{
		payloadType: payloadType,
		silence:     SilenceFrame(payloadType),
	}
}

// PayloadType returns the active G.711 payload type (PayloadTypePCMU or PayloadTypePCMA).
func (s *UplinkSink) PayloadType() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.payloadType
}

// SetPayloadType switches the G.711 encoding payload type and silence frame,
// resetting buffered frames if the codec changed.
func (s *UplinkSink) SetPayloadType(payloadType int) {
	if payloadType != PayloadTypePCMA {
		payloadType = PayloadTypePCMU
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.payloadType == payloadType {
		return
	}
	s.payloadType = payloadType
	s.silence = SilenceFrame(payloadType)
	s.accum = nil
	s.frames = nil
}

// Feed ingests little-endian Int16 mono PCM samples at sampleRate (8000..192000 Hz),
// resamples to 8000 Hz, encodes to G.711, and enqueues complete 160-byte frames.
// Invalid sample rates, empty inputs, or odd trailing bytes are handled defensively.
func (s *UplinkSink) Feed(pcm []byte, sampleRate int) {
	if len(pcm) < 2 || sampleRate < MinUplinkSampleRate || sampleRate > MaxUplinkSampleRate {
		return
	}
	// Truncate misaligned odd trailing byte defensively.
	nSamples := len(pcm) / 2

	s.mu.Lock()
	defer s.mu.Unlock()

	if sampleRate == G711SampleRate {
		s.lastRate = sampleRate
		s.acc = 0
		s.weight = 0
		for i := 0; i < nSamples; i++ {
			sample := int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2]))
			s.accum = append(s.accum, s.encodeSample(sample))
		}
	} else {
		if s.lastRate != sampleRate {
			s.lastRate = sampleRate
			s.acc = 0
			s.weight = 0
		}
		step := float64(sampleRate) / float64(G711SampleRate)
		for i := 0; i < nSamples; i++ {
			sample := float64(int16(binary.LittleEndian.Uint16(pcm[i*2 : i*2+2])))
			rem := step - s.weight
			if 1.0 < rem {
				s.acc += sample
				s.weight += 1.0
				continue
			}
			// Complete current output bin using fractional area averaging.
			s.acc += sample * rem
			outVal := clampInt16(math.Round(s.acc / step))
			s.accum = append(s.accum, s.encodeSample(outVal))

			left := 1.0 - rem
			s.acc = sample * left
			s.weight = left
		}
	}

	for len(s.accum) >= G711FrameBytes {
		frame := make([]byte, G711FrameBytes)
		copy(frame, s.accum[:G711FrameBytes])
		s.accum = s.accum[G711FrameBytes:]

		if len(s.frames) >= UplinkMaxFrames {
			// Drop oldest frame for low-latency live speech.
			s.frames = s.frames[1:]
		}
		s.frames = append(s.frames, frame)
	}
	// Prevent backing-array growth of s.accum over long calls.
	if len(s.accum) == 0 && cap(s.accum) > G711FrameBytes*4 {
		s.accum = nil
	}
}

func (s *UplinkSink) encodeSample(sample int16) byte {
	if s.payloadType == PayloadTypePCMA {
		return LinearToALaw(sample)
	}
	return LinearToULaw(sample)
}

// NextFrame returns the next queued 160-byte G.711 frame, or a 160-byte G.711
// silence frame when the jitter buffer is empty.
func (s *UplinkSink) NextFrame() []byte {
	frame, ok := s.TryNextFrame()
	if ok {
		return frame
	}
	out := make([]byte, len(s.silence))
	copy(out, s.silence)
	return out
}

// TryNextFrame dequeues the next queued 160-byte G.711 frame, returning (nil, false)
// when the buffer is empty.
func (s *UplinkSink) TryNextFrame() ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.frames) == 0 {
		return nil, false
	}
	frame := s.frames[0]
	s.frames[0] = nil
	s.frames = s.frames[1:]
	return frame, true
}

// BufferedFrames returns the number of 20ms G.711 frames currently queued.
func (s *UplinkSink) BufferedFrames() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.frames)
}

// Clear resets the resampler state, accumulator, and jitter buffer.
func (s *UplinkSink) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRate = 0
	s.acc = 0
	s.weight = 0
	s.accum = nil
	s.frames = nil
}

func clampInt16(v float64) int16 {
	if v > math.MaxInt16 {
		return math.MaxInt16
	}
	if v < math.MinInt16 {
		return math.MinInt16
	}
	return int16(v)
}
