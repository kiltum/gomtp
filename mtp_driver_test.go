package gomtp

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"testing"

	"github.com/kiltum/gomtp/internal/mtp"
)

// scriptedTransport serves queued device bytes and records host writes.
type scriptedTransport struct {
	in      bytes.Buffer
	written bytes.Buffer
}

func (s *scriptedTransport) Read(ctx context.Context, p []byte) (int, error) {
	if s.in.Len() == 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > s.in.Len() {
		n = s.in.Len()
	}
	if n > 7 {
		n = 7 // exercise chunking
	}
	return s.in.Read(p[:n])
}

func (s *scriptedTransport) Write(ctx context.Context, p []byte) error {
	_, err := s.written.Write(p)
	return err
}

func (s *scriptedTransport) Close() error { return nil }

func (s *scriptedTransport) response(code uint16, tid uint32, params ...uint32) {
	n := 12 + 4*len(params)
	h := make([]byte, 12)
	binary.LittleEndian.PutUint32(h[0:], uint32(n))
	binary.LittleEndian.PutUint16(h[4:], 3)
	binary.LittleEndian.PutUint16(h[6:], code)
	binary.LittleEndian.PutUint32(h[8:], tid)
	s.in.Write(h)
	for _, p := range params {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], p)
		s.in.Write(b[:])
	}
}

func (s *scriptedTransport) data(tid uint32, payload []byte) {
	h := make([]byte, 12)
	binary.LittleEndian.PutUint32(h[0:], uint32(12+len(payload)))
	binary.LittleEndian.PutUint16(h[4:], 2)
	binary.LittleEndian.PutUint32(h[8:], tid)
	s.in.Write(h)
	s.in.Write(payload)
}

func TestRootParentMapping(t *testing.T) {
	ctx := context.Background()
	tr := &scriptedTransport{}
	tr.response(0x2001, 0) // OpenSession
	drv, err := newUSBDriver(ctx, tr)
	if err != nil {
		t.Fatalf("newUSBDriver: %v", err)
	}
	tr.written.Reset()

	// List(root=0) must query parent 0xffffffff, not 0.
	tr.data(1, []byte{0, 0, 0, 0})
	tr.response(0x2001, 1)
	if _, err := drv.List(ctx, 0x10001, 0); err != nil {
		t.Fatalf("List: %v", err)
	}
	var want bytes.Buffer
	want.Write(commandBytes(mtp.OpGetObjectHandles, 1, 0x10001, 0, 0xffffffff))
	if !bytes.Equal(tr.written.Bytes(), want.Bytes()) {
		t.Fatalf("List wrote %x, want %x", tr.written.Bytes(), want.Bytes())
	}
	tr.written.Reset()

	// List(non-root) passes the handle through.
	tr.data(2, []byte{0, 0, 0, 0})
	tr.response(0x2001, 2)
	if _, err := drv.List(ctx, 0x10001, 4); err != nil {
		t.Fatalf("List non-root: %v", err)
	}
	if !bytes.HasPrefix(tr.written.Bytes(), commandBytes(mtp.OpGetObjectHandles, 2, 0x10001, 0, 4)) {
		t.Fatalf("List non-root wrote %x", tr.written.Bytes())
	}
	tr.written.Reset()

	// Mkdir(root=0) sends parent 0xffffffff in command and dataset.
	tr.response(0x2001, 3, 0x10001, 0xffffffff, 99)
	obj, err := drv.Mkdir(ctx, 0x10001, 0, "Books")
	if err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if obj.Handle != 99 {
		t.Fatalf("Mkdir handle = %d, want 99", obj.Handle)
	}
	written := tr.written.Bytes()
	if !bytes.HasPrefix(written, commandBytes(mtp.OpSendObjectInfo, 3, 0x10001, 0xffffffff)) {
		t.Fatalf("Mkdir wrote %x", written)
	}
	tr.written.Reset()

	// Upload(root=0) send object info with parent 0xffffffff and then data.
	tr.response(0x2001, 4, 0x10001, 0xffffffff, 100)
	tr.response(0x2001, 5)
	if _, err := drv.Upload(ctx, 0x10001, 0, "a.txt", bytes.NewReader([]byte("hello")), 5); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if !bytes.HasPrefix(tr.written.Bytes(), commandBytes(mtp.OpSendObjectInfo, 4, 0x10001, 0xffffffff)) {
		t.Fatalf("Upload wrote %x", tr.written.Bytes())
	}
	_ = drv.Close()
}

func commandBytes(code uint16, tid uint32, params ...uint32) []byte {
	n := 12 + 4*len(params)
	buf := make([]byte, n)
	binary.LittleEndian.PutUint32(buf[0:], uint32(n))
	binary.LittleEndian.PutUint16(buf[4:], 1)
	binary.LittleEndian.PutUint16(buf[6:], code)
	binary.LittleEndian.PutUint32(buf[8:], tid)
	for i, p := range params {
		binary.LittleEndian.PutUint32(buf[12+4*i:], p)
	}
	return buf
}
