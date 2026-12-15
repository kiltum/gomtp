package gomtp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"
	"unicode/utf16"

	"github.com/kiltum/gomtp/internal/mtp"
)

// scriptedTransport serves queued device bytes and records host writes.
type scriptedTransport struct {
	in          bytes.Buffer
	written     bytes.Buffer
	closed      bool
	failCmdCode uint16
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
	if s.failCmdCode != 0 && len(p) >= 12 &&
		binary.LittleEndian.Uint16(p[4:6]) == 1 &&
		binary.LittleEndian.Uint16(p[6:8]) == s.failCmdCode {
		return errors.New("simulated USB write failure")
	}
	_, err := s.written.Write(p)
	return err
}

func (s *scriptedTransport) Close() error {
	s.closed = true
	return nil
}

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
	drv, err := newUSBDriver(ctx, tr, nil)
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

	// Upload(root=0) checks the parent for collisions, then sends object info
	// with parent 0xffffffff and the data phase.
	tr.data(4, []byte{0, 0, 0, 0})
	tr.response(0x2001, 4)
	tr.response(0x2001, 5, 0x10001, 0xffffffff, 100)
	tr.response(0x2001, 6)
	if _, err := drv.Upload(ctx, 0x10001, 0, "a.txt", bytes.NewReader([]byte("hello")), 5, false); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if !bytes.Contains(tr.written.Bytes(), commandBytes(mtp.OpSendObjectInfo, 5, 0x10001, 0xffffffff)) {
		t.Fatalf("Upload wrote %x", tr.written.Bytes())
	}
	_ = drv.Close()
}

func TestListNormalizesRootParent(t *testing.T) {
	ctx := context.Background()
	tr := &scriptedTransport{}
	tr.response(0x2001, 0) // OpenSession
	drv, err := newUSBDriver(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr.data(1, []byte{1, 0, 0, 0, 5, 0, 0, 0})
	tr.response(0x2001, 1)
	tr.data(2, testObjectInfoBytes("foo.txt", 0xffffffff))
	tr.response(0x2001, 2)
	objs, err := drv.List(ctx, 0x10001, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objs) != 1 || objs[0].Handle != 5 || objs[0].Name != "foo.txt" || objs[0].Parent != 0 {
		t.Fatalf("unexpected objects: %+v", objs)
	}
}

func TestUploadErrAlreadyExistsAndOverwrite(t *testing.T) {
	ctx := context.Background()

	// Default: existing file -> ErrAlreadyExists, no SendObjectInfo sent.
	tr := &scriptedTransport{}
	tr.response(0x2001, 0)
	drv, err := newUSBDriver(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr.written.Reset()
	tr.data(1, []byte{1, 0, 0, 0, 5, 0, 0, 0})
	tr.response(0x2001, 1)
	tr.data(2, testObjectInfoBytes("a.txt", 0xffffffff))
	tr.response(0x2001, 2)
	if _, err := drv.Upload(ctx, 0x10001, 0, "a.txt", bytes.NewReader([]byte("hello")), 5, false); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("upload duplicate err = %v, want ErrAlreadyExists", err)
	}
	if bytes.Contains(tr.written.Bytes(), commandBytes(mtp.OpSendObjectInfo, 3, 0x10001, 0xffffffff)) {
		t.Fatalf("duplicate upload should not send SendObjectInfo: %x", tr.written.Bytes())
	}
	_ = drv.Close()

	// WithOverwrite: deletes the old handle, then uploads the new file.
	tr2 := &scriptedTransport{}
	tr2.response(0x2001, 0)
	drv2, err := newUSBDriver(ctx, tr2, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr2.written.Reset()
	tr2.data(1, []byte{1, 0, 0, 0, 5, 0, 0, 0})
	tr2.response(0x2001, 1)
	tr2.data(2, testObjectInfoBytes("a.txt", 0xffffffff))
	tr2.response(0x2001, 2)
	tr2.response(0x2001, 3) // DeleteObject old handle
	tr2.response(0x2001, 4, 0x10001, 0xffffffff, 55)
	tr2.response(0x2001, 5) // SendObject
	obj, err := drv2.Upload(ctx, 0x10001, 0, "a.txt", bytes.NewReader([]byte("hello")), 5, true)
	if err != nil {
		t.Fatalf("overwrite upload: %v", err)
	}
	if obj.Handle != 55 || obj.Parent != 0 {
		t.Fatalf("overwrite result = %+v", obj)
	}
	if !bytes.Contains(tr2.written.Bytes(), commandBytes(mtp.OpDeleteObject, 3, 5, 0)) {
		t.Fatalf("overwrite did not delete old handle: %x", tr2.written.Bytes())
	}
	if !bytes.Contains(tr2.written.Bytes(), commandBytes(mtp.OpSendObjectInfo, 4, 0x10001, 0xffffffff)) {
		t.Fatalf("overwrite did not send SendObjectInfo: %x", tr2.written.Bytes())
	}
}

type failAfterReader struct {
	n int
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.n <= 0 {
		return 0, errors.New("local read failure")
	}
	if len(p) > r.n {
		p = p[:r.n]
	}
	for i := range p {
		p[i] = 'x'
	}
	r.n -= len(p)
	return len(p), nil
}

func TestUploadImmediateReaderFailureLeavesDeviceUntouched(t *testing.T) {
	ctx := context.Background()
	tr := &scriptedTransport{}
	tr.response(0x2001, 0) // OpenSession
	reopened := 0
	drv, err := newUSBDriver(ctx, tr, func(ctx context.Context) (mtp.Transport, error) {
		reopened++
		return nil, errors.New("unexpected reopen")
	})
	if err != nil {
		t.Fatal(err)
	}
	tr.written.Reset()
	// The reader fails while prefetching the first chunk: Upload must not even
	// list the parent or create an object.
	_, err = drv.Upload(ctx, 0x10001, 0, "bad.bin", &failAfterReader{n: 8 << 10}, 100<<10, false)
	if err == nil {
		t.Fatal("expected upload failure")
	}
	if reopened != 0 {
		t.Fatalf("reopen count = %d, want 0", reopened)
	}
	if tr.written.Len() != 0 {
		t.Fatalf("Upload sent %x after prefetch reader error", tr.written.Bytes())
	}
	_ = drv.Close()
}

func TestUploadTransportFailureCleansUpViaReopen(t *testing.T) {
	ctx := context.Background()
	tr1 := &scriptedTransport{}
	tr1.response(0x2001, 0) // OpenSession
	// Upload checks parent: empty.
	tr1.data(1, []byte{0, 0, 0, 0})
	tr1.response(0x2001, 1)
	// SendObjectInfo creates handle 42; then SendObject command write fails.
	tr1.response(0x2001, 2, 0x10001, 0xffffffff, 42)
	tr1.failCmdCode = mtp.OpSendObject

	tr2 := &scriptedTransport{}
	tr2.response(0x2001, 0) // OpenSession on reopened transport
	tr2.response(0x2001, 1) // DeleteObject partial handle 42

	reopened := 0
	reopen := func(ctx context.Context) (mtp.Transport, error) {
		reopened++
		return tr2, nil
	}
	drv, err := newUSBDriver(ctx, tr1, reopen)
	if err != nil {
		t.Fatal(err)
	}
	tr1.written.Reset()
	_, err = drv.Upload(ctx, 0x10001, 0, "bad.bin", bytes.NewReader([]byte("hello")), 5, false)
	if err == nil {
		t.Fatal("expected upload failure")
	}
	if reopened != 1 {
		t.Fatalf("reopen count = %d, want 1", reopened)
	}
	if !tr1.closed {
		t.Fatal("broken transport was not closed")
	}
	if !bytes.HasPrefix(tr2.written.Bytes(), commandBytes(mtp.OpOpenSession, 0, 1)) {
		t.Fatalf("reopened transport missing OpenSession: %x", tr2.written.Bytes())
	}
	if !bytes.Contains(tr2.written.Bytes(), commandBytes(mtp.OpDeleteObject, 1, 42, 0)) {
		t.Fatalf("cleanup did not delete partial handle 42: %x", tr2.written.Bytes())
	}
	// The driver must have installed the reopened session for future calls.
	tr2.data(2, []byte{1, 0, 0, 0, 1, 0, 1, 0}) // GetStorageIDs: [0x10001]
	tr2.response(0x2001, 2)
	tr2.data(3, testStorageInfoBytes("Internal"))
	tr2.response(0x2001, 3)
	storages, err := drv.Storages(ctx)
	if err != nil {
		t.Fatalf("Storages after cleanup reopen: %v", err)
	}
	if len(storages) != 1 || storages[0].ID != 0x10001 || storages[0].Name != "Internal" {
		t.Fatalf("unexpected storages after reopen: %+v", storages)
	}
	_ = drv.Close()
}

func testStorageInfoBytes(desc string) []byte {
	b := make([]byte, 0, 64)
	b = binary.LittleEndian.AppendUint16(b, 1) // storage type
	b = binary.LittleEndian.AppendUint16(b, 0) // fs type
	b = binary.LittleEndian.AppendUint16(b, 0) // access capability
	b = binary.LittleEndian.AppendUint64(b, 100)
	b = binary.LittleEndian.AppendUint64(b, 50)
	b = binary.LittleEndian.AppendUint32(b, 0)
	b = append(b, ptpStringBytes(desc)...)
	b = append(b, ptpStringBytes("")...)
	return b
}

func testObjectInfoBytes(name string, parent uint32) []byte {
	b := make([]byte, 52)
	binary.LittleEndian.PutUint32(b[0:], 0x10001)
	binary.LittleEndian.PutUint16(b[4:], 0x3000) // file
	binary.LittleEndian.PutUint32(b[8:], 3)      // size
	binary.LittleEndian.PutUint32(b[38:], parent)
	b = append(b, ptpStringBytes(name)...)
	b = append(b, ptpStringBytes("")...)
	b = append(b, ptpStringBytes("")...)
	b = append(b, ptpStringBytes("")...)
	return b
}

func ptpStringBytes(s string) []byte {
	if s == "" {
		return []byte{0}
	}
	units := utf16.Encode([]rune(s))
	out := []byte{byte(len(units) + 1)}
	for _, u := range units {
		out = binary.LittleEndian.AppendUint16(out, u)
	}
	return append(out, 0, 0)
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
