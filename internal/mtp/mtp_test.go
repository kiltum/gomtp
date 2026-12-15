package mtp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
)

// fakeTransport serves scripted device->host bytes and records host writes.
// Reads are served in small chunks to exercise container reassembly.
type fakeTransport struct {
	in       bytes.Buffer
	maxChunk int
	written  bytes.Buffer
	readErr  error
	closed   bool
}

func (f *fakeTransport) Read(ctx context.Context, p []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if f.readErr != nil {
		return 0, f.readErr
	}
	if f.in.Len() == 0 {
		return 0, errors.New("fake transport: no more data")
	}
	n := len(p)
	if f.maxChunk > 0 && n > f.maxChunk {
		n = f.maxChunk
	}
	if n > f.in.Len() {
		n = f.in.Len()
	}
	return f.in.Read(p[:n])
}

func (f *fakeTransport) Write(ctx context.Context, p []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.written.Write(p)
	return nil
}

func (f *fakeTransport) Close() error {
	f.closed = true
	return nil
}

func (f *fakeTransport) queueResponse(code uint16, tid uint32, params ...uint32) {
	n := containerHeaderSize + 4*len(params)
	h := encodeHeader(containerHeader{Length: uint32(n), Type: containerResponse, Code: code, TransactionID: tid})
	f.in.Write(h[:])
	for _, p := range params {
		_ = binary.Write(&f.in, binary.LittleEndian, p)
	}
}

func (f *fakeTransport) queueData(code uint16, tid uint32, payload []byte) {
	h, _ := dataHeader(code, tid, uint32(len(payload)))
	f.in.Write(h[:])
	f.in.Write(payload)
}

func encodeString(s string) []byte {
	var e encoder
	if err := e.str(s); err != nil {
		panic(err)
	}
	return e.buf
}

func testDeviceInfoDataset() []byte {
	var e encoder
	e.u16(100)
	e.u32(6)
	e.u16(1)
	_ = e.str("microsoft.com/MTP")
	e.u16(0)
	encodeUint16Array(&e, []uint16{0x1001, 0x1002})
	encodeUint16Array(&e, nil)
	encodeUint16Array(&e, nil)
	encodeUint16Array(&e, nil)
	encodeUint16Array(&e, []uint16{0x3801})
	_ = e.str("ONYX")
	_ = e.str("BOOX Note")
	_ = e.str("1.0")
	_ = e.str("SN-123")
	return e.buf
}

func testObjectInfoDataset(name string, size uint32, format uint16, parent uint32) []byte {
	oi := &ObjectInfo{
		StorageID:            0x00010001,
		ObjectFormat:         format,
		ObjectCompressedSize: uint64(size),
		ParentObject:         parent,
		Filename:             name,
	}
	b, err := encodeObjectInfo(oi)
	if err != nil {
		panic(err)
	}
	return b
}

func newOpenedSession(t *testing.T, f *fakeTransport) *Session {
	t.Helper()
	f.queueResponse(responseOK, 0)
	s := NewSession(f)
	if err := s.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	f.written.Reset()
	return s
}

func TestOpenSessionAndTransactionIDs(t *testing.T) {
	f := &fakeTransport{}
	// OpenSession is transaction 0; next operation is transaction 1.
	f.queueResponse(responseOK, 0)
	f.queueResponse(responseOK, 1) // CloseSession
	s := NewSession(f)
	if err := s.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	got := f.written.Bytes()
	var want []byte
	want = append(want, commandContainer(OpOpenSession, 0, defaultSessionID)...)
	want = append(want, commandContainer(OpCloseSession, 1)...)
	if !bytes.Equal(got, want) {
		t.Fatalf("written containers mismatch:\n got %x\nwant %x", got, want)
	}
}

func TestOpenSessionBusyError(t *testing.T) {
	f := &fakeTransport{}
	f.queueResponse(0x201e, 0) // SessionAlreadyOpen
	s := NewSession(f)
	err := s.Open(context.Background())
	if !errors.Is(err, ErrDeviceBusy) {
		t.Fatalf("Open error = %v, want ErrDeviceBusy", err)
	}
}

func TestTransactionIDMismatchBreaksSession(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	f.queueResponse(responseOK, 99)
	_, err := s.StorageIDs(context.Background())
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("StorageIDs error = %v, want malformed", err)
	}
	_, err = s.StorageIDs(context.Background())
	if !errors.Is(err, ErrDisconnected) {
		t.Fatalf("subsequent call error = %v, want disconnected/broken", err)
	}
}

func TestGetDeviceInfoChunkedUTF16(t *testing.T) {
	f := &fakeTransport{maxChunk: 7}
	s := newOpenedSession(t, f)
	f.queueData(OpGetDeviceInfo, 1, testDeviceInfoDataset())
	f.queueResponse(responseOK, 1)
	info, err := s.DeviceInfo(context.Background())
	if err != nil {
		t.Fatalf("DeviceInfo: %v", err)
	}
	if info.Manufacturer != "ONYX" || info.Model != "BOOX Note" || info.SerialNumber != "SN-123" {
		t.Fatalf("unexpected device info: %+v", info)
	}
	if len(info.OperationsSupported) != 2 || info.OperationsSupported[0] != 0x1001 {
		t.Fatalf("unexpected operations: %v", info.OperationsSupported)
	}
	// Verify the command container written first.
	cmd := commandContainer(OpGetDeviceInfo, 1)
	if !bytes.HasPrefix(f.written.Bytes(), cmd) {
		t.Fatalf("missing GetDeviceInfo command, wrote %x", f.written.Bytes())
	}
}

func TestStorageInfoAndHandles(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)

	// GetStorageIDs (tid 1)
	ids := make([]byte, 4+8)
	binary.LittleEndian.PutUint32(ids, 2)
	binary.LittleEndian.PutUint32(ids[4:], 0x10001)
	binary.LittleEndian.PutUint32(ids[8:], 0x20002)
	f.queueData(OpGetStorageIDs, 1, ids)
	f.queueResponse(responseOK, 1)
	gotIDs, err := s.StorageIDs(context.Background())
	if err != nil || len(gotIDs) != 2 || gotIDs[1] != 0x20002 {
		t.Fatalf("StorageIDs = %v, %v", gotIDs, err)
	}

	// GetStorageInfo (tid 2)
	var e encoder
	e.u16(4)
	e.u16(2)
	e.u16(0)
	e.u64(64 << 30)
	e.u64(32 << 30)
	e.u32(100)
	_ = e.str("Internal shared storage")
	_ = e.str("sdcard")
	f.queueData(OpGetStorageInfo, 2, e.buf)
	f.queueResponse(responseOK, 2)
	si, err := s.StorageInfo(context.Background(), 0x10001)
	if err != nil {
		t.Fatalf("StorageInfo: %v", err)
	}
	if si.MaxCapacity != 64<<30 || si.FreeSpace != 32<<30 || si.Description != "Internal shared storage" || si.VolumeLabel != "sdcard" {
		t.Fatalf("unexpected storage info: %+v", si)
	}

	// GetObjectHandles (tid 3): empty result
	empty := make([]byte, 4)
	f.queueData(OpGetObjectHandles, 3, empty)
	f.queueResponse(responseOK, 3)
	handles, err := s.ObjectHandles(context.Background(), 0x10001, 0)
	if err != nil || len(handles) != 0 {
		t.Fatalf("ObjectHandles empty = %v, %v", handles, err)
	}

	// GetObjectInfo (tid 4) with a Cyrillic name and folder.
	f.queueData(OpGetObjectInfo, 4, testObjectInfoDataset("Книги", 0, ObjectFormatAssociation, 0))
	f.queueResponse(responseOK, 4)
	oi, err := s.ObjectInfo(context.Background(), 7)
	if err != nil {
		t.Fatalf("ObjectInfo: %v", err)
	}
	if oi.Filename != "Книги" || !oi.IsDir() || oi.ParentObject != 0 || oi.StorageID != 0x10001 {
		t.Fatalf("unexpected object info: %+v", oi)
	}

	// DeleteObject (tid 5) params are [handle, 0].
	offset := f.written.Len()
	f.queueResponse(responseOK, 5)
	if err := s.DeleteObject(context.Background(), 7); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	want := commandContainer(OpDeleteObject, 5, 7, 0)
	if !bytes.Equal(f.written.Bytes()[offset:], want) {
		t.Fatalf("DeleteObject wrote %x, want %x", f.written.Bytes()[offset:], want)
	}
}

func TestTextError(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	f.queueResponse(0x2009, 1) // InvalidObjectHandle
	_, err := s.ObjectInfo(context.Background(), 42)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	var re *ResponseError
	if !errors.As(err, &re) || re.Code != 0x2009 || re.Op != OpGetObjectInfo {
		t.Fatalf("expected ResponseError, got %#v", err)
	}
	// A device error response does not desynchronize the session.
	f.queueResponse(0x200f, 2) // AccessDenied
	if err := s.DeleteObject(context.Background(), 1); !errors.Is(err, ErrPermission) {
		t.Fatalf("DeleteObject err = %v, want ErrPermission", err)
	}
}

func TestSendObjectInfoAndFolderCreation(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	// SendObjectInfo (tid 1) response carries storage, parent, handle.
	f.queueResponse(responseOK, 1, 0x10001, 0, 55)
	info := &ObjectInfo{
		StorageID:       0x10001,
		ObjectFormat:    ObjectFormatAssociation,
		ParentObject:    0,
		AssociationType: AssociationTypeGenericFolder,
		Filename:        "Книги",
	}
	handle, err := s.SendObjectInfo(context.Background(), 0x10001, 0, info)
	if err != nil {
		t.Fatalf("SendObjectInfo: %v", err)
	}
	if handle != 55 {
		t.Fatalf("handle = %d, want 55", handle)
	}
	written := f.written.Bytes()
	// First container must be the 2-param command.
	cmd := commandContainer(OpSendObjectInfo, 1, 0x10001, 0)
	if !bytes.HasPrefix(written, cmd) {
		t.Fatalf("missing SendObjectInfo command: %x", written)
	}
	// Followed by a data container whose header length covers header+dataset.
	data := written[len(cmd):]
	hdr, err := decodeHeader(data)
	if err != nil {
		t.Fatalf("decode header: %v", err)
	}
	if hdr.Type != containerData || hdr.Code != OpSendObjectInfo || hdr.TransactionID != 1 {
		t.Fatalf("unexpected data header: %+v", hdr)
	}
	dataset := data[containerHeaderSize:hdr.Length]
	oi, err := decodeObjectInfo(dataset)
	if err != nil {
		t.Fatalf("decode ObjectInfo from upload: %v", err)
	}
	if oi.Filename != "Книги" || oi.ObjectFormat != ObjectFormatAssociation || oi.AssociationType != AssociationTypeGenericFolder {
		t.Fatalf("unexpected ObjectInfo sent: %+v", oi)
	}
	// No SendObject follows for folders.
	if len(data) != int(hdr.Length) {
		t.Fatalf("unexpected extra bytes after ObjectInfo dataset")
	}
}

func TestSendObjectStreaming(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	payload := bytes.Repeat([]byte("fb2-data-"), 10000) // 90 KB, spans chunks
	f.queueResponse(responseOK, 1)
	if err := s.SendObject(context.Background(), bytes.NewReader(payload), int64(len(payload))); err != nil {
		t.Fatalf("SendObject: %v", err)
	}
	written := f.written.Bytes()
	cmd := commandContainer(OpSendObject, 1)
	if !bytes.HasPrefix(written, cmd) {
		t.Fatalf("missing SendObject command")
	}
	body := written[len(cmd):]
	hdr, err := decodeHeader(body)
	if err != nil {
		t.Fatalf("header: %v", err)
	}
	if hdr.Type != containerData || hdr.Code != OpSendObject || hdr.TransactionID != 1 {
		t.Fatalf("unexpected data header %+v", hdr)
	}
	if hdr.Length != uint32(containerHeaderSize+len(payload)) {
		t.Fatalf("data length = %d, want %d", hdr.Length, containerHeaderSize+len(payload))
	}
	if !bytes.Equal(body[containerHeaderSize:], payload) {
		t.Fatalf("payload mismatch")
	}
}

func TestSendObjectZeroLength(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	f.queueResponse(responseOK, 1)
	if err := s.SendObject(context.Background(), strings.NewReader(""), 0); err != nil {
		t.Fatalf("SendObject: %v", err)
	}
	want := append(commandContainer(OpSendObject, 1), make([]byte, 12)...)
	// fill data header
	hdr, _ := dataHeader(OpSendObject, 1, 0)
	copy(want[len(want)-12:], hdr[:])
	if !bytes.Equal(f.written.Bytes(), want) {
		t.Fatalf("zero-length SendObject wrote %x, want %x", f.written.Bytes(), want)
	}
}

func TestSendObjectImmediateReaderErrorPadsAndStaysSynced(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	f.queueResponse(responseOK, 1)
	err := s.SendObject(context.Background(), bytes.NewReader([]byte("short")), 100)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want unexpected EOF", err)
	}
	// The declared data phase is completed with zeros so the device is back in
	// command mode.
	written := f.written.Bytes()
	cmd := commandContainer(OpSendObject, 1)
	if !bytes.HasPrefix(written, cmd) {
		t.Fatalf("missing SendObject command")
	}
	body := written[len(cmd):]
	hdr, err := decodeHeader(body)
	if err != nil {
		t.Fatalf("decode data header: %v", err)
	}
	if hdr.Length != uint32(containerHeaderSize+100) || len(body) != int(hdr.Length) {
		t.Fatalf("padded data container length=%d wrote=%d, want %d", hdr.Length, len(body), containerHeaderSize+100)
	}
	for _, b := range body[containerHeaderSize:] {
		if b != 0 {
			t.Fatalf("padded payload contains non-zero byte %#x", b)
		}
	}
	f.queueResponse(responseOK, 2)
	if _, err := s.StorageIDs(context.Background()); err != nil {
		t.Fatalf("session should remain usable: %v", err)
	}
}

func TestSendObjectMidStreamReaderErrorPadsAndStaysSynced(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	const size = 100_000
	// First chunk (65524 bytes) succeeds, then the reader returns an error.
	r := io.MultiReader(bytes.NewReader(bytes.Repeat([]byte{'a'}, readChunkSize-12)), errReader{})
	f.queueResponse(responseOK, 1)
	err := s.SendObject(context.Background(), r, size)
	if err == nil {
		t.Fatal("expected reader error")
	}
	// The data container must have received all declared bytes (zero-padded).
	written := f.written.Bytes()
	cmd := commandContainer(OpSendObject, 1)
	if !bytes.HasPrefix(written, cmd) {
		t.Fatalf("missing SendObject command")
	}
	body := written[len(cmd):]
	hdr, err := decodeHeader(body)
	if err != nil {
		t.Fatalf("decode data header: %v", err)
	}
	if hdr.Length != uint32(containerHeaderSize+size) {
		t.Fatalf("data container length = %d, want %d", hdr.Length, containerHeaderSize+size)
	}
	if len(body) != int(hdr.Length) {
		t.Fatalf("wrote %d body bytes, want %d", len(body), hdr.Length)
	}
	// Session is synchronized: a following command works with the next tid.
	f.queueResponse(responseOK, 2)
	if _, err := s.StorageIDs(context.Background()); err != nil {
		t.Fatalf("session should remain usable after padded failure: %v", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("local read failure") }

func TestGetObjectStreaming(t *testing.T) {
	f := &fakeTransport{maxChunk: 100}
	s := newOpenedSession(t, f)
	payload := bytes.Repeat([]byte{0xab, 0xcd}, 50_000) // 100 KB
	f.queueData(OpGetObject, 1, payload)
	f.queueResponse(responseOK, 1)
	var out bytes.Buffer
	n, err := s.GetObject(context.Background(), 77, &out)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if n != int64(len(payload)) || !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("downloaded %d bytes, match=%v", n, bytes.Equal(out.Bytes(), payload))
	}
	// Verify command params.
	if !bytes.HasPrefix(f.written.Bytes(), commandContainer(OpGetObject, 1, 77)) {
		t.Fatalf("unexpected GetObject command: %x", f.written.Bytes())
	}
}

func TestGetObjectDeviceError(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	f.queueResponse(0x2009, 1) // InvalidObjectHandle, no data phase
	var out bytes.Buffer
	_, err := s.GetObject(context.Background(), 99, &out)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	// Session remains usable after a clean error response.
	f.queueResponse(responseOK, 2)
	if _, err := s.StorageIDs(context.Background()); err != nil {
		t.Fatalf("session unusable after error response: %v", err)
	}
}

func TestWriterErrorBreaksStream(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	f.queueData(OpGetObject, 1, make([]byte, 200_000))
	f.queueResponse(responseOK, 1)
	_, err := s.GetObject(context.Background(), 1, errWriter{})
	if err == nil {
		t.Fatal("expected writer error")
	}
	if _, err := s.StorageIDs(context.Background()); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("session should be broken after writer error, got %v", err)
	}
}

type errWriter struct{}

func (errWriter) Write(p []byte) (int, error) { return 0, errors.New("disk full") }

func TestContextCancelledBeforeWrite(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.StorageIDs(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestMalformedDataBounded(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	// Data container claiming 17 MB exceeds maxControlDataSize.
	big := make([]byte, 12)
	binary.LittleEndian.PutUint32(big[0:4], uint32(17<<20))
	binary.LittleEndian.PutUint16(big[4:6], containerData)
	binary.LittleEndian.PutUint16(big[6:8], OpGetDeviceInfo)
	binary.LittleEndian.PutUint32(big[8:12], 1)
	f.in.Write(big)
	_, err := s.DeviceInfo(context.Background())
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

func TestStringEncodingRoundTrip(t *testing.T) {
	for _, s := range []string{"", "book.fb2", "Книги", "日本語", "emoji 📚"} {
		var e encoder
		if err := e.str(s); err != nil {
			t.Fatalf("str(%q): %v", s, err)
		}
		d := decoder{b: e.buf}
		got := d.str()
		if err := d.done(); err != nil {
			t.Fatalf("decode %q: %v", s, err)
		}
		if got != s {
			t.Fatalf("round trip %q -> %q", s, got)
		}
	}
	// Explicitly check the UTF-16LE wire format of a Cyrillic name.
	var e encoder
	_ = e.str("Д")
	units := utf16.Encode([]rune("Д"))
	want := []byte{2, byte(units[0]), byte(units[0] >> 8), 0, 0}
	if !bytes.Equal(e.buf, want) {
		t.Fatalf("encoded %x, want %x", e.buf, want)
	}
}

func TestMalformedDatasetErrors(t *testing.T) {
	if _, err := decodeDeviceInfo([]byte{1, 2}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("truncated device info err = %v", err)
	}
	if _, err := decodeObjectInfo([]byte{0, 0, 0}); !errors.Is(err, ErrMalformed) {
		t.Fatalf("truncated object info err = %v", err)
	}
	if _, err := decodeUint32Array([]byte{1, 0, 0, 0, 1}); err == nil {
		t.Fatal("expected truncated array error")
	}
	var e encoder
	e.u32(2)
	e.u16(0x1001)
	// Truncated uint16 array in device info.
	if _, err := decodeDeviceInfo(append([]byte{0, 0, 0, 0, 0, 0, 0}, e.buf[:2]...)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("expected malformed error, got %v", err)
	}
}

func TestParseMTPTime(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"20241215T123456", "2024-12-15T12:34:56Z"},
		{"20241215T123456.0Z", "2024-12-15T12:34:56Z"},
		{"20241215T123456.500Z", "2024-12-15T12:34:56.5Z"},
		{"20241215T153456+0300", "2024-12-15T12:34:56Z"},
		{"20241215T123456-05:30", "2024-12-15T18:04:56Z"},
		{" 2024-01-02T03:04:05 ", ""}, // wrong separator/format
		{"20241215T123456.123456789+00:00", "2024-12-15T12:34:56.123456789Z"},
	}
	for _, c := range cases {
		got := parseMTPTime(c.in)
		if c.want == "" {
			if !got.IsZero() {
				t.Errorf("parseMTPTime(%q) = %v, want zero", c.in, got)
			}
			continue
		}
		if got.IsZero() || got.Format(time.RFC3339Nano) != c.want {
			t.Errorf("parseMTPTime(%q) = %v, want %s", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "bogus", "20241215T123456.", "20241215T123456.abc", "20241215T123456+25:00", "20241215T123456+99", "20241215T123456+03000"} {
		if got := parseMTPTime(bad); !got.IsZero() {
			t.Errorf("parseMTPTime(%q) = %v, want zero", bad, got)
		}
	}
}

func TestObjectInfoEncodeFormat(t *testing.T) {
	oi := &ObjectInfo{
		StorageID:            1,
		ObjectFormat:         ObjectFormatAssociation,
		ObjectCompressedSize: 0,
		ParentObject:         2,
		AssociationType:      AssociationTypeGenericFolder,
		Filename:             "Books",
	}
	b, err := encodeObjectInfo(oi)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 52 {
		t.Fatalf("dataset too short: %d", len(b))
	}
	if binary.LittleEndian.Uint32(b[0:4]) != 1 ||
		binary.LittleEndian.Uint16(b[4:6]) != ObjectFormatAssociation ||
		binary.LittleEndian.Uint32(b[38:42]) != 2 ||
		binary.LittleEndian.Uint16(b[42:44]) != AssociationTypeGenericFolder {
		t.Fatalf("unexpected fixed fields: %x", b[:52])
	}
	var e encoder
	_ = e.str("Books")
	if !bytes.Equal(b[52:52+len(e.buf)], e.buf) {
		t.Fatalf("filename encoding mismatch")
	}
	// Empty dates encode as zero-length strings.
	dec, err := decodeObjectInfo(b)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Filename != "Books" || !dec.IsDir() || !dec.ModificationDate.IsZero() {
		t.Fatalf("decoded %+v", dec)
	}
}

func TestOpenRecoversStaleSession(t *testing.T) {
	f := &fakeTransport{}
	f.queueResponse(0x201e, 0)     // OpenSession -> SessionAlreadyOpen
	f.queueResponse(responseOK, 1) // CloseSession of stale session
	f.queueResponse(responseOK, 2) // retried OpenSession
	s := NewSession(f)
	if err := s.Open(context.Background()); err != nil {
		t.Fatalf("Open with stale session: %v", err)
	}
	var want []byte
	want = append(want, commandContainer(OpOpenSession, 0, defaultSessionID)...)
	want = append(want, commandContainer(OpCloseSession, 1)...)
	want = append(want, commandContainer(OpOpenSession, 2, defaultSessionID)...)
	if !bytes.Equal(f.written.Bytes(), want) {
		t.Fatalf("written containers mismatch:\n got %x\nwant %x", f.written.Bytes(), want)
	}
}

func TestCloseAfterBrokenSkipsCloseSession(t *testing.T) {
	f := &fakeTransport{}
	s := newOpenedSession(t, f)
	// No queued response: StorageIDs fails on transport read => broken.
	if _, err := s.StorageIDs(context.Background()); err == nil {
		t.Fatal("expected transport error")
	}
	f.written.Reset()
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close after broken: %v", err)
	}
	if f.written.Len() != 0 {
		t.Fatalf("Close after broken wrote %x; must not send CloseSession to a desynced session", f.written.Bytes())
	}
}

func TestClassifyResponse(t *testing.T) {
	cases := []struct {
		code uint16
		want error
	}{
		{0x2003, ErrDisconnected}, // SessionNotOpen
		{0x2005, ErrUnsupported},  // OperationNotSupported
		{0x2006, ErrUnsupported},  // ParameterNotSupported
		{0x200b, ErrUnsupported},  // InvalidObjectFormatCode
		{0x2014, ErrUnsupported},  // SpecificationByFormatUnsupported
		{0x2008, ErrNotFound},     // InvalidStorageID
		{0x2009, ErrNotFound},     // InvalidObjectHandle
		{0x2015, ErrNotFound},     // NoValidObjectInfo
		{0x201a, ErrNotFound},     // InvalidParentObject
		{0x2010, nil},             // NoThumbnailPresent: not NotFound
		{0x200c, ErrStorageFull},  // StoreFull
		{0x200d, ErrPermission},   // ObjectWriteProtected
		{0x200e, ErrPermission},   // StoreReadOnly
		{0x200f, ErrPermission},   // AccessDenied
		{0x2019, ErrDeviceBusy},   // DeviceBusy
		{0x201e, ErrDeviceBusy},   // SessionAlreadyOpen
		{0x201d, ErrInvalidArgument},
		{0x201f, ErrTimeout},
		{0x2002, nil}, // GeneralError
		{0x2001, nil}, // OK (not normally an error)
	}
	for _, tc := range cases {
		err := &ResponseError{Op: OpGetObjectInfo, Code: tc.code}
		if tc.want == nil {
			if got := classifyResponse(tc.code); got != nil {
				t.Errorf("classifyResponse(0x%04x) = %v, want nil", tc.code, got)
			}
			if errors.Unwrap(err) != nil {
				t.Errorf("Unwrap(0x%04x) = %v, want nil", tc.code, errors.Unwrap(err))
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("0x%04x should not be ErrNotFound", tc.code)
			}
			continue
		}
		if !errors.Is(err, tc.want) {
			t.Errorf("errors.Is(0x%04x, %v) = false, want true", tc.code, tc.want)
		}
	}
}

func TestSessionAcquireRespectsContext(t *testing.T) {
	s := NewSession(&fakeTransport{})
	s.sem <- struct{}{} // lock held
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire with canceled context = %v, want context.Canceled", err)
	}
	<-s.sem
}

type serialDetectTransport struct {
	mu        sync.Mutex
	in        bytes.Buffer
	active    int32
	maxActive int32
	writes    int32
}

func (s *serialDetectTransport) Read(ctx context.Context, p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.in.Len() == 0 {
		return 0, errors.New("no scripted response")
	}
	n := len(p)
	if n > s.in.Len() {
		n = s.in.Len()
	}
	return s.in.Read(p[:n])
}

func (s *serialDetectTransport) Write(ctx context.Context, p []byte) error {
	cur := atomic.AddInt32(&s.active, 1)
	defer atomic.AddInt32(&s.active, -1)
	for {
		max := atomic.LoadInt32(&s.maxActive)
		if cur <= max || atomic.CompareAndSwapInt32(&s.maxActive, max, cur) {
			break
		}
	}
	time.Sleep(2 * time.Millisecond)
	s.mu.Lock()
	s.writes++
	s.mu.Unlock()
	return nil
}

func (s *serialDetectTransport) Close() error { return nil }

func (s *serialDetectTransport) queueStorageIDs(tid uint32) {
	payload := make([]byte, 8)
	binary.LittleEndian.PutUint32(payload, 1)
	binary.LittleEndian.PutUint32(payload[4:], 0x10001)
	dh, _ := dataHeader(OpGetStorageIDs, tid, uint32(len(payload)))
	rh := encodeHeader(containerHeader{Length: 12, Type: containerResponse, Code: responseOK, TransactionID: tid})
	s.mu.Lock()
	s.in.Write(dh[:])
	s.in.Write(payload)
	s.in.Write(rh[:])
	s.mu.Unlock()
}

func TestSessionSerializesConcurrentOperations(t *testing.T) {
	tr := &serialDetectTransport{}
	resp0 := encodeHeader(containerHeader{Length: 12, Type: containerResponse, Code: responseOK, TransactionID: 0})
	tr.in.Write(resp0[:])
	const n = 8
	for i := uint32(1); i <= n; i++ {
		tr.queueStorageIDs(i)
	}
	s := NewSession(tr)
	if err := s.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, err := s.StorageIDs(context.Background())
			if err == nil && (len(ids) != 1 || ids[0] != 0x10001) {
				err = errors.New("unexpected StorageIDs result")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent StorageIDs: %v", err)
		}
	}
	if max := atomic.LoadInt32(&tr.maxActive); max != 1 {
		t.Fatalf("max concurrent transport writes = %d, want 1", max)
	}
	if w := atomic.LoadInt32(&tr.writes); w != n+1 {
		t.Fatalf("writes = %d, want %d", w, n+1)
	}
}
