//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"io"
	"testing"
)

func TestDevicePCMVoiceSwitch(t *testing.T) {
	// Opposite signs on the two channels expose mixing and unsigned decoding.
	stereo := func(samples ...int16) []byte {
		var b []byte
		for _, s := range samples {
			b = binary.LittleEndian.AppendUint16(b, uint16(s))
			b = binary.LittleEndian.AppendUint16(b, uint16(-s))
		}
		return b
	}
	for _, tc := range []struct {
		rate int
		want []byte
	}{
		{24000, stereo(-30000, -15000, 0, 15000, 30000, 30000)},
		{32000, stereo(-30000, -10000, 10000, 30000, 30000)},
		{48000, stereo(-30000, 0, 30000)},
		{24000, stereo(-30000, -15000, 0, 15000, 30000, 30000)},
	} {
		r := devicePCM(bytes.NewReader(stereo(-30000, 0, 30000)), tc.rate)
		var got bytes.Buffer
		// Split frames across reads, including the final frame.
		buf := make([]byte, 3)
		for {
			n, err := r.Read(buf)
			got.Write(buf[:n])
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got.Bytes(), tc.want) {
			t.Errorf("%d Hz: %x want %x", tc.rate, got.Bytes(), tc.want)
		}
	}
}

func TestDevicePCMDuration(t *testing.T) {
	for _, rate := range []int{24000, 32000, 44100, 48000} {
		n, err := io.Copy(io.Discard, devicePCM(bytes.NewReader(make([]byte, 4*rate)), rate))
		if err != nil || n != 48000*4 {
			t.Errorf("%d Hz: one second produced %d bytes, err=%v", rate, n, err)
		}
	}
}
