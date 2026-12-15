package mtp

import (
	"encoding/binary"
	"fmt"
	"unicode/utf16"
)

// encoder appends little-endian PTP fields to a byte slice.
type encoder struct{ buf []byte }

func (e *encoder) u16(v uint16) {
	e.buf = binary.LittleEndian.AppendUint16(e.buf, v)
}

func (e *encoder) u32(v uint32) {
	e.buf = binary.LittleEndian.AppendUint32(e.buf, v)
}

func (e *encoder) u64(v uint64) {
	e.buf = binary.LittleEndian.AppendUint64(e.buf, v)
}

// str encodes a PTP string: one-byte length (including the UTF-16 NUL
// terminator) followed by UTF-16LE code units. An empty string is a single
// zero length byte.
func (e *encoder) str(s string) error {
	if s == "" {
		e.buf = append(e.buf, 0)
		return nil
	}
	units := utf16.Encode([]rune(s))
	if len(units)+1 > 255 {
		return fmt.Errorf("%w: string %q is longer than 254 UTF-16 code units", ErrUnsupported, s)
	}
	e.buf = append(e.buf, byte(len(units)+1))
	for _, u := range units {
		e.buf = binary.LittleEndian.AppendUint16(e.buf, u)
	}
	e.buf = append(e.buf, 0, 0)
	return nil
}

// decoder reads little-endian PTP fields with sticky error handling.
type decoder struct {
	b   []byte
	off int
	err error
}

func (d *decoder) fail(err error) {
	if d.err == nil {
		d.err = err
	}
}

func (d *decoder) need(n int) bool {
	if d.err != nil {
		return false
	}
	if n < 0 || d.off > len(d.b)-n {
		d.fail(fmt.Errorf("%w: truncated dataset at offset %d (need %d, have %d)", ErrMalformed, d.off, n, len(d.b)-d.off))
		return false
	}
	return true
}

func (d *decoder) remaining() int {
	if d.err != nil {
		return 0
	}
	return len(d.b) - d.off
}

func (d *decoder) u8() uint8 {
	if !d.need(1) {
		return 0
	}
	v := d.b[d.off]
	d.off++
	return v
}

func (d *decoder) u16() uint16 {
	if !d.need(2) {
		return 0
	}
	v := binary.LittleEndian.Uint16(d.b[d.off:])
	d.off += 2
	return v
}

func (d *decoder) u32() uint32 {
	if !d.need(4) {
		return 0
	}
	v := binary.LittleEndian.Uint32(d.b[d.off:])
	d.off += 4
	return v
}

func (d *decoder) u64() uint64 {
	if !d.need(8) {
		return 0
	}
	v := binary.LittleEndian.Uint64(d.b[d.off:])
	d.off += 8
	return v
}

func (d *decoder) str() string {
	n := int(d.u8())
	if d.err != nil || n == 0 {
		return ""
	}
	if !d.need(n * 2) {
		return ""
	}
	raw := d.b[d.off : d.off+n*2]
	d.off += n * 2
	units := make([]uint16, n)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(raw[2*i:])
	}
	for len(units) > 0 && units[len(units)-1] == 0 {
		units = units[:len(units)-1]
	}
	return string(utf16.Decode(units))
}

func encodeUint16Array(e *encoder, v []uint16) {
	e.u32(uint32(len(v)))
	for _, x := range v {
		e.u16(x)
	}
}

func decodeUint16Array(d *decoder) []uint16 {
	n := d.u32()
	if d.err != nil {
		return nil
	}
	if uint64(n) > uint64(d.remaining()/2) {
		d.fail(fmt.Errorf("%w: uint16 array claims %d elements, only %d available", ErrMalformed, n, d.remaining()/2))
		return nil
	}
	out := make([]uint16, n)
	for i := range out {
		out[i] = d.u16()
	}
	return out
}

func decodeUint32Array(data []byte) ([]uint32, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if len(data) < 4 {
		return nil, fmt.Errorf("%w: uint32 array shorter than its count field", ErrMalformed)
	}
	count := int(binary.LittleEndian.Uint32(data))
	avail := (len(data) - 4) / 4
	if count > avail {
		return nil, fmt.Errorf("%w: uint32 array claims %d elements, only %d available", ErrMalformed, count, avail)
	}
	out := make([]uint32, count)
	for i := range out {
		out[i] = binary.LittleEndian.Uint32(data[4+4*i:])
	}
	return out, nil
}
