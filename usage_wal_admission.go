package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// SQLite's published WAL envelope only. No page or row parsing: SQLite
// still loads the authoritative read-only snapshot and verifies its data.
// https://sqlite.org/fileformat2.html#walformat
const (
	walHeaderBytes       = 32
	walFrameHeaderBytes  = 24
	walAdmissionMaxBytes = 64 << 20
)

// Require the complete, bounded WAL envelope to end at a proved commit
// before asking SQLite to open a private isolated source. Even a valid
// committed prefix cannot certify a torn, stale, or uncommitted tail.
// Leave an ambiguous whole file set untouched rather than declaring it
// healthy and eventually deleting its only saved original.
func verifiedOfflineWALPageSize(path string, expected os.FileInfo) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(expected, info) || expected.Size() != info.Size() || !expected.ModTime().Equal(info.ModTime()) {
		return 0, errors.Join(errRecoveryIdentity, err)
	}
	if info.Size() > walAdmissionMaxBytes {
		return 0, errRecoveryIdentity
	}
	var hdr [walHeaderBytes]byte
	if _, err = io.ReadFull(f, hdr[:]); err != nil {
		return 0, errors.Join(errRecoveryIdentity, err)
	}
	var order binary.ByteOrder
	switch binary.BigEndian.Uint32(hdr[:4]) {
	case 0x377f0682:
		order = binary.LittleEndian
	case 0x377f0683:
		order = binary.BigEndian
	default:
		return 0, errRecoveryIdentity
	}
	size := int64(binary.BigEndian.Uint32(hdr[8:12]))
	if binary.BigEndian.Uint32(hdr[4:8]) != 3007000 || size < 512 || size > 65536 || size&(size-1) != 0 {
		return 0, errRecoveryIdentity
	}
	s0, s1 := walAdmissionChecksum(order, hdr[:24], 0, 0)
	if !walAdmissionMatch(hdr[24:], s0, s1) {
		return 0, errRecoveryIdentity
	}
	frameBytes := size + walFrameHeaderBytes
	bodyBytes := info.Size() - walHeaderBytes
	if bodyBytes < frameBytes || bodyBytes%frameBytes != 0 {
		return 0, errRecoveryIdentity
	}
	frame := make([]byte, frameBytes)
	lastCommit := false
	for unread := bodyBytes; unread > 0; unread -= frameBytes {
		if _, err = io.ReadFull(f, frame); err != nil {
			return 0, errors.Join(errRecoveryIdentity, err)
		}
		if binary.BigEndian.Uint32(frame[:4]) == 0 || !bytes.Equal(hdr[16:24], frame[8:16]) {
			return 0, errRecoveryIdentity
		}
		s0, s1 = walAdmissionChecksum(order, frame[:8], s0, s1)
		s0, s1 = walAdmissionChecksum(order, frame[walFrameHeaderBytes:], s0, s1)
		if !walAdmissionMatch(frame[16:24], s0, s1) {
			return 0, errRecoveryIdentity
		}
		lastCommit = binary.BigEndian.Uint32(frame[4:8]) != 0
	}
	if !lastCommit {
		return 0, errRecoveryIdentity
	}
	current, err := usageFileIdentity(path)
	if err != nil || !os.SameFile(current, info) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return 0, errors.Join(errRecoveryIdentity, err)
	}
	return size, nil
}

func walAdmissionChecksum(order binary.ByteOrder, data []byte, s0, s1 uint32) (uint32, uint32) {
	for i := 0; i < len(data); i += 8 {
		s0 += order.Uint32(data[i:i+4]) + s1
		s1 += order.Uint32(data[i+4:i+8]) + s0
	}
	return s0, s1
}

func walAdmissionMatch(data []byte, s0, s1 uint32) bool {
	return binary.BigEndian.Uint32(data[:4]) == s0 && binary.BigEndian.Uint32(data[4:8]) == s1
}
