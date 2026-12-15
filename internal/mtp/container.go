package mtp

import (
	"encoding/binary"
	"fmt"
)

const (
	containerCommand  uint16 = 0x0001
	containerData     uint16 = 0x0002
	containerResponse uint16 = 0x0003
	containerEvent    uint16 = 0x0004

	containerHeaderSize = 12

	// Upper bound for non-object data phases (device info, metadata, handle
	// lists). Object payloads are streamed and bounded by their container
	// length instead.
	maxControlDataSize = 16 << 20
	// PTP responses carry at most 5 parameters; allow a little slack.
	maxResponseParams = 16
)

// MTP/PTP operation codes.
const (
	OpGetDeviceInfo    uint16 = 0x1001
	OpOpenSession      uint16 = 0x1002
	OpCloseSession     uint16 = 0x1003
	OpGetStorageIDs    uint16 = 0x1004
	OpGetStorageInfo   uint16 = 0x1005
	OpGetObjectHandles uint16 = 0x1007
	OpGetObjectInfo    uint16 = 0x1008
	OpGetObject        uint16 = 0x1009
	OpDeleteObject     uint16 = 0x100b
	OpSendObjectInfo   uint16 = 0x100c
	OpSendObject       uint16 = 0x100d
)

const responseOK uint16 = 0x2001

type containerHeader struct {
	Length        uint32
	Type          uint16
	Code          uint16
	TransactionID uint32
}

func encodeHeader(h containerHeader) [containerHeaderSize]byte {
	var b [containerHeaderSize]byte
	binary.LittleEndian.PutUint32(b[0:4], h.Length)
	binary.LittleEndian.PutUint16(b[4:6], h.Type)
	binary.LittleEndian.PutUint16(b[6:8], h.Code)
	binary.LittleEndian.PutUint32(b[8:12], h.TransactionID)
	return b
}

func decodeHeader(b []byte) (containerHeader, error) {
	if len(b) < containerHeaderSize {
		return containerHeader{}, fmt.Errorf("%w: container header too short (%d bytes)", ErrMalformed, len(b))
	}
	h := containerHeader{
		Length:        binary.LittleEndian.Uint32(b[0:4]),
		Type:          binary.LittleEndian.Uint16(b[4:6]),
		Code:          binary.LittleEndian.Uint16(b[6:8]),
		TransactionID: binary.LittleEndian.Uint32(b[8:12]),
	}
	if h.Length < containerHeaderSize {
		return containerHeader{}, fmt.Errorf("%w: container length %d below header size", ErrMalformed, h.Length)
	}
	return h, nil
}

// commandContainer builds a command container (header followed by params).
func commandContainer(code uint16, tid uint32, params ...uint32) []byte {
	n := containerHeaderSize + 4*len(params)
	buf := make([]byte, n)
	h := encodeHeader(containerHeader{
		Length:        uint32(n),
		Type:          containerCommand,
		Code:          code,
		TransactionID: tid,
	})
	copy(buf, h[:])
	for i, p := range params {
		binary.LittleEndian.PutUint32(buf[containerHeaderSize+4*i:], p)
	}
	return buf
}

// dataHeader builds the header for a data container with payloadLen payload
// bytes (the encoded Length includes the 12-byte header).
func dataHeader(code uint16, tid uint32, payloadLen uint32) ([containerHeaderSize]byte, error) {
	if payloadLen > 0xffffffff-containerHeaderSize {
		return [containerHeaderSize]byte{}, fmt.Errorf("%w: data payload too large (%d bytes)", ErrUnsupported, payloadLen)
	}
	return encodeHeader(containerHeader{
		Length:        payloadLen + containerHeaderSize,
		Type:          containerData,
		Code:          code,
		TransactionID: tid,
	}), nil
}
