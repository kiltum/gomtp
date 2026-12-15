package mtp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"
)

const (
	defaultSessionID uint32 = 1
	readChunkSize           = 64 << 10
)

// Response is a parsed MTP response container.
type Response struct {
	Code          uint16
	Params        []uint32
	TransactionID uint32
}

// Session implements the pure-Go MTP/PTP state machine over a Transport.
// Public operations are serialized: concurrent callers queue (respecting
// their context) instead of interleaving MTP transactions. Use one Session
// per Transport.
type Session struct {
	sem    chan struct{}
	t      Transport
	tid    uint32
	open   bool
	broken bool

	// Bytes already received from the transport but not yet consumed.
	buf  []byte
	rbuf []byte
}

func NewSession(t Transport) *Session {
	return &Session{t: t, sem: make(chan struct{}, 1)}
}

// acquire takes the session's operation lock or returns early if ctx is done.
func (s *Session) acquire(ctx context.Context) (func(), error) {
	select {
	case s.sem <- struct{}{}:
		return func() { <-s.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Broken reports whether the session needs to be closed and reopened.
func (s *Session) Broken() bool { return s.broken }

func (s *Session) checkUsable() error {
	if s.t == nil {
		return fmt.Errorf("%w: device is closed", ErrDisconnected)
	}
	if s.broken {
		return fmt.Errorf("%w: session is in an inconsistent state; close and reopen the device", ErrDisconnected)
	}
	return nil
}

func (s *Session) checkOpen() error {
	if err := s.checkUsable(); err != nil {
		return err
	}
	if !s.open {
		return fmt.Errorf("%w: no open MTP session", ErrDisconnected)
	}
	return nil
}

// Open performs OpenSession.
func (s *Session) Open(ctx context.Context) error {
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := s.checkUsable(); err != nil {
		return err
	}
	if s.open {
		return fmt.Errorf("mtp: session is already open")
	}
	err = s.openOnce(ctx)
	var re *ResponseError
	if err != nil && errors.As(err, &re) && re.Code == 0x201e {
		// SessionAlreadyOpen: we already hold the USB interface exclusively,
		// so this is a stale session from a crashed previous host. Close it
		// and retry once.
		if cerr := s.closeStale(ctx); cerr == nil {
			err = s.openOnce(ctx)
		}
	}
	if err != nil {
		return err
	}
	s.open = true
	return nil
}

func (s *Session) openOnce(ctx context.Context) error {
	tid, err := s.begin(ctx, OpOpenSession, defaultSessionID)
	if err != nil {
		return err
	}
	_, err = s.readResponse(ctx, OpOpenSession, tid)
	return err
}

func (s *Session) closeStale(ctx context.Context) error {
	tid, err := s.begin(ctx, OpCloseSession)
	if err != nil {
		return err
	}
	_, err = s.readResponse(ctx, OpCloseSession, tid)
	return err
}

// Close performs CloseSession. Network/USB resources are owned by the caller
// via Transport.Close. If the session is broken (for example, mid-upload or
// desynchronized), Close does not send CloseSession: the device may still be
// in a data phase and would misinterpret the command bytes. The next Open
// recovers stale state after the backend drains/resets the endpoints.
func (s *Session) Close(ctx context.Context) error {
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if !s.open {
		return nil
	}
	s.open = false
	if s.t == nil || s.broken {
		return nil
	}
	tid, err := s.begin(ctx, OpCloseSession)
	if err != nil {
		return err
	}
	_, err = s.readResponse(ctx, OpCloseSession, tid)
	return err
}

func (s *Session) begin(ctx context.Context, op uint16, params ...uint32) (uint32, error) {
	if err := s.checkUsable(); err != nil {
		return 0, err
	}
	tid := s.tid
	s.tid++
	if err := s.writeAll(ctx, commandContainer(op, tid, params...)); err != nil {
		return 0, err
	}
	return tid, nil
}

func (s *Session) writeAll(ctx context.Context, p []byte) error {
	if err := ctx.Err(); err != nil {
		s.broken = true
		return err
	}
	if err := s.t.Write(ctx, p); err != nil {
		s.broken = true
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	return nil
}

func (s *Session) readFull(ctx context.Context, dst []byte) error {
	for len(dst) > 0 {
		if len(s.buf) > 0 {
			n := copy(dst, s.buf)
			dst = dst[n:]
			s.buf = s.buf[n:]
			continue
		}
		if err := ctx.Err(); err != nil {
			s.broken = true
			return err
		}
		if len(s.rbuf) == 0 {
			s.rbuf = make([]byte, readChunkSize)
		}
		n, err := s.t.Read(ctx, s.rbuf)
		if n > 0 {
			s.buf = s.rbuf[:n]
			continue
		}
		s.broken = true
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		return fmt.Errorf("%w: transport returned 0 bytes", ErrDisconnected)
	}
	return nil
}

func (s *Session) discard(ctx context.Context, n uint32) error {
	var scratch [4096]byte
	for n > 0 {
		chunk := uint32(len(scratch))
		if n < chunk {
			chunk = n
		}
		if err := s.readFull(ctx, scratch[:chunk]); err != nil {
			return err
		}
		n -= chunk
	}
	return nil
}

func (s *Session) readHeader(ctx context.Context) (containerHeader, error) {
	var raw [containerHeaderSize]byte
	for {
		if err := s.readFull(ctx, raw[:]); err != nil {
			return containerHeader{}, err
		}
		h, err := decodeHeader(raw[:])
		if err != nil {
			s.broken = true
			return containerHeader{}, err
		}
		if h.Type == containerEvent {
			// Events do not belong on the bulk pipe, but skip any that appear.
			if err := s.discard(ctx, h.Length-containerHeaderSize); err != nil {
				return containerHeader{}, err
			}
			continue
		}
		return h, nil
	}
}

func (s *Session) readResponseBody(ctx context.Context, h containerHeader, op uint16, tid uint32) (*Response, error) {
	if h.Type != containerResponse {
		s.broken = true
		return nil, fmt.Errorf("%w: expected response container, got type %d", ErrMalformed, h.Type)
	}
	payload := int(h.Length - containerHeaderSize)
	if payload%4 != 0 || payload/4 > maxResponseParams {
		s.broken = true
		return nil, fmt.Errorf("%w: response payload %d bytes", ErrMalformed, payload)
	}
	raw := make([]byte, payload)
	if err := s.readFull(ctx, raw); err != nil {
		return nil, err
	}
	resp := &Response{Code: h.Code, TransactionID: h.TransactionID}
	if payload > 0 {
		resp.Params = make([]uint32, payload/4)
		for i := range resp.Params {
			resp.Params[i] = binary.LittleEndian.Uint32(raw[4*i:])
		}
	}
	if h.TransactionID != tid && op != OpCloseSession {
		s.broken = true
		return resp, fmt.Errorf("%w: transaction ID mismatch: got %d, want %d", ErrMalformed, h.TransactionID, tid)
	}
	if resp.Code != responseOK {
		return resp, &ResponseError{Op: op, Code: resp.Code}
	}
	return resp, nil
}

func (s *Session) readResponse(ctx context.Context, op uint16, tid uint32) (*Response, error) {
	h, err := s.readHeader(ctx)
	if err != nil {
		return nil, err
	}
	return s.readResponseBody(ctx, h, op, tid)
}

// command sends a no-data operation and waits for its response.
func (s *Session) command(ctx context.Context, op uint16, params ...uint32) (*Response, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	tid, err := s.begin(ctx, op, params...)
	if err != nil {
		return nil, err
	}
	return s.readResponse(ctx, op, tid)
}

// getData sends an operation with a data-in phase and returns the payload.
func (s *Session) getData(ctx context.Context, op uint16, params ...uint32) ([]byte, *Response, error) {
	if err := s.checkOpen(); err != nil {
		return nil, nil, err
	}
	tid, err := s.begin(ctx, op, params...)
	if err != nil {
		return nil, nil, err
	}
	h, err := s.readHeader(ctx)
	if err != nil {
		return nil, nil, err
	}
	if h.Type == containerResponse {
		resp, err := s.readResponseBody(ctx, h, op, tid)
		return nil, resp, err
	}
	if h.Type != containerData {
		s.broken = true
		return nil, nil, fmt.Errorf("%w: expected data container, got type %d", ErrMalformed, h.Type)
	}
	if h.TransactionID != tid {
		s.broken = true
		return nil, nil, fmt.Errorf("%w: data transaction ID mismatch: got %d, want %d", ErrMalformed, h.TransactionID, tid)
	}
	payload := uint64(h.Length - containerHeaderSize)
	if payload > maxControlDataSize {
		s.broken = true
		return nil, nil, fmt.Errorf("%w: data phase too large for control operation (%d bytes)", ErrMalformed, payload)
	}
	data := make([]byte, int(payload))
	if err := s.readFull(ctx, data); err != nil {
		return nil, nil, err
	}
	resp, err := s.readResponse(ctx, op, tid)
	if err != nil {
		return nil, resp, err
	}
	return data, resp, nil
}

func (s *Session) DeviceInfo(ctx context.Context) (*DeviceInfo, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	data, _, err := s.getData(ctx, OpGetDeviceInfo)
	if err != nil {
		return nil, err
	}
	return decodeDeviceInfo(data)
}

func (s *Session) StorageIDs(ctx context.Context) ([]uint32, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	data, _, err := s.getData(ctx, OpGetStorageIDs)
	if err != nil {
		return nil, err
	}
	return decodeUint32Array(data)
}

func (s *Session) StorageInfo(ctx context.Context, storageID uint32) (*StorageInfo, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	data, _, err := s.getData(ctx, OpGetStorageInfo, storageID)
	if err != nil {
		return nil, err
	}
	return decodeStorageInfo(data)
}

func (s *Session) ObjectHandles(ctx context.Context, storageID, parent uint32) ([]uint32, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	data, _, err := s.getData(ctx, OpGetObjectHandles, storageID, 0, parent)
	if err != nil {
		return nil, err
	}
	return decodeUint32Array(data)
}

func (s *Session) ObjectInfo(ctx context.Context, handle uint32) (*ObjectInfo, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	data, _, err := s.getData(ctx, OpGetObjectInfo, handle)
	if err != nil {
		return nil, err
	}
	return decodeObjectInfo(data)
}

// GetObject downloads an object's data to w.
func (s *Session) GetObject(ctx context.Context, handle uint32, w io.Writer) (int64, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	if err := s.checkOpen(); err != nil {
		return 0, err
	}
	tid, err := s.begin(ctx, OpGetObject, handle)
	if err != nil {
		return 0, err
	}
	h, err := s.readHeader(ctx)
	if err != nil {
		return 0, err
	}
	if h.Type == containerResponse {
		_, err := s.readResponseBody(ctx, h, OpGetObject, tid)
		return 0, err
	}
	if h.Type != containerData {
		s.broken = true
		return 0, fmt.Errorf("%w: expected data container, got type %d", ErrMalformed, h.Type)
	}
	if h.TransactionID != tid {
		s.broken = true
		return 0, fmt.Errorf("%w: data transaction ID mismatch: got %d, want %d", ErrMalformed, h.TransactionID, tid)
	}
	remaining := int64(h.Length - containerHeaderSize)
	buf := make([]byte, readChunkSize)
	var total int64
	for remaining > 0 {
		n := len(buf)
		if int64(n) > remaining {
			n = int(remaining)
		}
		if err := s.readFull(ctx, buf[:n]); err != nil {
			return total, err
		}
		if _, err := w.Write(buf[:n]); err != nil {
			// The device still has payload queued; the stream is desynced.
			s.broken = true
			return total, err
		}
		total += int64(n)
		remaining -= int64(n)
	}
	if _, err := s.readResponse(ctx, OpGetObject, tid); err != nil {
		return total, err
	}
	return total, nil
}

// SendObjectInfo sends object metadata and returns the handle assigned by the
// device. For folders (ObjectFormatAssociation) this completes creation; no
// SendObject follows.
func (s *Session) SendObjectInfo(ctx context.Context, storageID, parent uint32, info *ObjectInfo) (uint32, error) {
	release, err := s.acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	if err := s.checkOpen(); err != nil {
		return 0, err
	}
	dataset, err := encodeObjectInfo(info)
	if err != nil {
		return 0, err
	}
	tid, err := s.begin(ctx, OpSendObjectInfo, storageID, parent)
	if err != nil {
		return 0, err
	}
	hdr, err := dataHeader(OpSendObjectInfo, tid, uint32(len(dataset)))
	if err != nil {
		return 0, err
	}
	pkt := make([]byte, containerHeaderSize+len(dataset))
	copy(pkt, hdr[:])
	copy(pkt[containerHeaderSize:], dataset)
	if err := s.writeAll(ctx, pkt); err != nil {
		return 0, err
	}
	resp, err := s.readResponse(ctx, OpSendObjectInfo, tid)
	if err != nil {
		return 0, err
	}
	if len(resp.Params) < 3 {
		return 0, fmt.Errorf("%w: SendObjectInfo response missing handle (params=%v)", ErrMalformed, resp.Params)
	}
	return resp.Params[2], nil
}

// SendObject streams exactly size bytes from r as the data phase of SendObject.
//
// If the reader fails (or the context is canceled) after the data phase has
// started, the remaining declared bytes are padded with zeros so the device
// finishes the transaction and returns to command mode. The caller (driver)
// then deletes the partial object.
func (s *Session) SendObject(ctx context.Context, r io.Reader, size int64) error {
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := s.checkOpen(); err != nil {
		return err
	}
	if size < 0 || size > int64(0xffffffff-containerHeaderSize) {
		return fmt.Errorf("%w: object size %d bytes", ErrUnsupported, size)
	}
	tid, err := s.begin(ctx, OpSendObject)
	if err != nil {
		return err
	}
	hdr, err := dataHeader(OpSendObject, tid, uint32(size))
	if err != nil {
		return err
	}
	if size == 0 {
		if err := s.writeAll(ctx, hdr[:]); err != nil {
			return err
		}
		_, err = s.readResponse(ctx, OpSendObject, tid)
		return err
	}

	buf := make([]byte, readChunkSize)
	remaining := uint64(size)
	first := true
	headerSent := false
	var streamErr error
	for remaining > 0 {
		if err := ctx.Err(); err != nil {
			streamErr = err
			break
		}
		off := 0
		if first {
			copy(buf, hdr[:])
			off = containerHeaderSize
			first = false
		}
		want := len(buf) - off
		if uint64(want) > remaining {
			want = int(remaining)
		}
		n, err := io.ReadFull(r, buf[off:off+want])
		if err != nil {
			streamErr = fmt.Errorf("mtp: reading upload data: %w", err)
			break
		}
		if err := s.writeAll(ctx, buf[:off+n]); err != nil {
			return err
		}
		headerSent = true
		remaining -= uint64(n)
	}
	if streamErr != nil {
		// Complete the declared data phase with zeros using a context that
		// cannot be canceled by the caller, otherwise the device remains stuck
		// waiting for payload bytes and later commands are misparsed.
		padCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if !headerSent {
			if err := s.writeAll(padCtx, hdr[:]); err != nil {
				return streamErr
			}
		}
		zeros := make([]byte, readChunkSize)
		for remaining > 0 {
			chunk := len(zeros)
			if uint64(chunk) > remaining {
				chunk = int(remaining)
			}
			if err := s.writeAll(padCtx, zeros[:chunk]); err != nil {
				return streamErr
			}
			remaining -= uint64(chunk)
		}
		_, _ = s.readResponse(padCtx, OpSendObject, tid)
		return streamErr
	}
	_, err = s.readResponse(ctx, OpSendObject, tid)
	return err
}

func (s *Session) DeleteObject(ctx context.Context, handle uint32) error {
	release, err := s.acquire(ctx)
	if err != nil {
		return err
	}
	defer release()
	_, err = s.command(ctx, OpDeleteObject, handle, 0)
	return err
}
