package podcast

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func box(typ string, body []byte) []byte {
	b := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(b, uint32(8+len(body)))
	copy(b[4:], typ)
	return append(b, body...)
}

func mvhdV0(timescale, duration uint32) []byte {
	body := make([]byte, 100)
	binary.BigEndian.PutUint32(body[12:], timescale)
	binary.BigEndian.PutUint32(body[16:], duration)
	return box("mvhd", body)
}

func mvhdV1(timescale uint32, duration uint64) []byte {
	body := make([]byte, 112)
	body[0] = 1
	binary.BigEndian.PutUint32(body[20:], timescale)
	binary.BigEndian.PutUint64(body[24:], duration)
	return box("mvhd", body)
}

func writeTemp(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(p, data, 0o644))
	return p
}

func TestGetAudioLength_MP4MoovAfterMdat(t *testing.T) {
	var f bytes.Buffer
	f.Write(box("ftyp", []byte("M4A \x00\x00\x00\x00isomM4A ")))
	f.Write(box("mdat", make([]byte, 4096)))
	f.Write(box("moov", append(box("udta", nil), mvhdV0(44100, 44100*3725)...)))

	length, err := GetAudioLength(writeTemp(t, "a.m4a", f.Bytes()))
	require.NoError(t, err)
	assert.Equal(t, int64(3725), length)
}

func TestGetAudioLength_MP4Version1AndLargesize(t *testing.T) {
	var f bytes.Buffer
	f.Write(box("ftyp", []byte("M4A \x00\x00\x00\x00")))
	f.Write(box("moov", mvhdV1(1000, 1000*7261)))
	// 64-bit-size mdat after moov.
	mdat := make([]byte, 16+64)
	binary.BigEndian.PutUint32(mdat, 1)
	copy(mdat[4:], "mdat")
	binary.BigEndian.PutUint64(mdat[8:], uint64(len(mdat)))
	f.Write(mdat)

	length, err := GetAudioLength(writeTemp(t, "b.m4a", f.Bytes()))
	require.NoError(t, err)
	assert.Equal(t, int64(7261), length)
}

func TestGetAudioLength_MP4MissingMoov(t *testing.T) {
	var f bytes.Buffer
	f.Write(box("ftyp", []byte("M4A \x00\x00\x00\x00")))
	f.Write(box("mdat", make([]byte, 64)))

	_, err := GetAudioLength(writeTemp(t, "c.m4a", f.Bytes()))
	assert.ErrorContains(t, err, `no "moov" box`)
}
