package podcast

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gorm.io/gorm"
	"k8s.io/klog/v2"
)

// isMP4 reports whether header (the first bytes of a file) looks like an
// ISO base media file (MP4/M4A/M4B/MOV): its first box is "ftyp".
func isMP4(header []byte) bool {
	return len(header) >= 8 && bytes.Equal(header[4:8], []byte("ftyp"))
}

// mp4Duration returns the duration in seconds of an MP4-family file, read
// from the movie header (moov/mvhd) box. Only box headers are read - mdat
// (the bulk of the file) is skipped by seeking - so this is cheap even for
// multi-hundred-MB files, and works whether moov is before or after mdat.
func mp4Duration(r io.ReadSeeker, size int64) (int64, error) {
	moovStart, moovEnd, err := findBox(r, 0, size, "moov")
	if err != nil {
		return -1, err
	}
	mvhdStart, mvhdEnd, err := findBox(r, moovStart, moovEnd, "mvhd")
	if err != nil {
		return -1, err
	}

	if _, err := r.Seek(mvhdStart, io.SeekStart); err != nil {
		return -1, err
	}
	body := make([]byte, min64(mvhdEnd-mvhdStart, 32))
	if _, err := io.ReadFull(r, body); err != nil {
		return -1, fmt.Errorf("read mvhd: %w", err)
	}

	var timescale uint32
	var duration uint64
	switch body[0] { // version
	case 0:
		if len(body) < 20 {
			return -1, errors.New("mvhd v0 too short")
		}
		timescale = binary.BigEndian.Uint32(body[12:16])
		duration = uint64(binary.BigEndian.Uint32(body[16:20]))
	case 1:
		if len(body) < 32 {
			return -1, errors.New("mvhd v1 too short")
		}
		timescale = binary.BigEndian.Uint32(body[20:24])
		duration = binary.BigEndian.Uint64(body[24:32])
	default:
		return -1, fmt.Errorf("unsupported mvhd version %d", body[0])
	}
	if timescale == 0 {
		return -1, errors.New("mvhd timescale is 0")
	}
	return int64(duration / uint64(timescale)), nil
}

// findBox scans the sibling boxes in [start, end) for one of the given type,
// returning the byte range of its body (after the box header).
func findBox(r io.ReadSeeker, start, end int64, boxType string) (int64, int64, error) {
	hdr := make([]byte, 16)
	for pos := start; pos+8 <= end; {
		if _, err := r.Seek(pos, io.SeekStart); err != nil {
			return 0, 0, err
		}
		if _, err := io.ReadFull(r, hdr[:8]); err != nil {
			return 0, 0, fmt.Errorf("read box header at %d: %w", pos, err)
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := string(hdr[4:8])
		headerLen := int64(8)
		switch boxSize {
		case 0: // box extends to end of enclosing container
			boxSize = end - pos
		case 1: // 64-bit largesize follows the type
			if _, err := io.ReadFull(r, hdr[8:16]); err != nil {
				return 0, 0, fmt.Errorf("read largesize at %d: %w", pos, err)
			}
			boxSize = int64(binary.BigEndian.Uint64(hdr[8:16]))
			headerLen = 16
		}
		if boxSize < headerLen || pos+boxSize > end {
			return 0, 0, fmt.Errorf("malformed %q box at %d (size %d)", typ, pos, boxSize)
		}
		if typ == boxType {
			return pos + headerLen, pos + boxSize, nil
		}
		pos += boxSize
	}
	return 0, 0, fmt.Errorf("no %q box found", boxType)
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// BackfillAudioLengths recomputes Length for downloaded episodes whose
// length is unknown (<= 0) - e.g. MP4/M4A episodes downloaded before
// GetAudioLength understood that format. Rows whose AudioFile isn't a
// local filename (legacy rows holding a remote URL) are skipped.
func BackfillAudioLengths(db *gorm.DB, config Config) {
	var episodes []Episode
	if err := db.Where("audio_file != ? AND length <= 0", "").Find(&episodes).Error; err != nil {
		klog.Errorf("audio length backfill: list episodes: %s", err)
		return
	}

	fixed := 0
	for _, ep := range episodes {
		if strings.Contains(ep.AudioFile, "/") {
			continue
		}
		path := filepath.Join(config.FileHome, ep.PodcastID, ep.AudioFile)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		length, err := GetAudioLength(path)
		if err != nil || length <= 0 {
			continue
		}
		if err := db.Model(&Episode{}).
			Where("podcast_id = ? AND id = ?", ep.PodcastID, ep.Id).
			Update("length", length).Error; err != nil {
			klog.Errorf("audio length backfill: update episode %s: %s", ep.Id, err)
			continue
		}
		fixed++
	}
	klog.Infof("audio length backfill: set length on %d of %d episodes missing one", fixed, len(episodes))
}
