package mp4

import (
	"bytes"
	"encoding/binary"
)

func singleBox(data []byte, kind string) []byte {
	var found []byte
	for len(data) >= 8 {
		size := int64(binary.BigEndian.Uint32(data))
		if size < 8 || size > int64(len(data)) {
			return nil
		}
		if string(data[4:8]) == kind {
			if found != nil {
				return nil
			}
			found = data[8:size]
		}
		data = data[size:]
	}
	if len(data) != 0 {
		return nil
	}
	return found
}

func splitDescriptor(data []byte, kind byte) ([]byte, []byte, bool) {
	tag, length, off, ok := readDescriptorHeader(data, 0)
	if !ok || tag != kind || length > len(data)-off {
		return nil, nil, false
	}
	return data[off : off+length], data[off+length:], true
}

func MatchesNativeAACLC(init []byte, cfg AudioConfig) bool {
	if cfg.ObjectType != 2 || cfg.ChanConfig != 2 || (cfg.FreqIndex != 3 && cfg.FreqIndex != 4) {
		return false
	}
	data := init
	for _, kind := range []string{"moov", "trak", "mdia", "minf", "stbl", "stsd"} {
		data = singleBox(data, kind)
	}
	if len(data) < 16 || binary.BigEndian.Uint64(data) != 1 || int64(binary.BigEndian.Uint32(data[8:])) != int64(len(data)-8) {
		return false
	}
	entry := data[16:]
	if len(entry) < 28 || binary.BigEndian.Uint16(entry[8:]) != 0 || binary.BigEndian.Uint16(entry[16:]) != 2 {
		return false
	}
	rate := uint32(44100)
	if cfg.FreqIndex == 3 {
		rate = 48000
	}
	if binary.BigEndian.Uint32(entry[24:]) != rate<<16 {
		return false
	}
	children := entry[28:]
	switch string(data[12:16]) {
	case "mp4a":
	case "enca":
		if string(singleBox(singleBox(children, "sinf"), "frma")) != "mp4a" {
			return false
		}
	default:
		return false
	}
	esds := singleBox(children, "esds")
	if len(esds) < 4 || binary.BigEndian.Uint32(esds) != 0 {
		return false
	}
	es, rest, ok := splitDescriptor(esds[4:], 3)
	if !ok || len(rest) != 0 || len(es) < 3 || es[2]&0xe0 != 0 {
		return false
	}
	decoder, rest, ok := splitDescriptor(es[3:], 4)
	if !ok || len(decoder) < 13 || decoder[0] != 0x40 || decoder[1]&0xfe != 0x14 {
		return false
	}
	sl, rest, ok := splitDescriptor(rest, 6)
	if !ok || len(rest) != 0 || !bytes.Equal(sl, []byte{2}) {
		return false
	}
	asc, rest, ok := splitDescriptor(decoder[13:], 5)
	if !ok || len(rest) != 0 || len(asc) < 2 || binary.BigEndian.Uint16(asc) != uint16(2<<11|cfg.FreqIndex<<7|2<<3) { //nolint:gosec // validated frequency index
		return false
	}
	return len(asc) == 2 || bytes.Equal(asc[2:], []byte{0x56, 0xe5, 0x00})
}
