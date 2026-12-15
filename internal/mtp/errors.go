package mtp

import (
	"context"
	"errors"
	"fmt"
)

// Sentinel errors shared with the public gomtp package.
var (
	ErrNotFound        = errors.New("not found")
	ErrTimeout         = errors.New("timeout")
	ErrPermission      = errors.New("permission denied")
	ErrDeviceBusy      = errors.New("device busy")
	ErrUnsupported     = errors.New("unsupported")
	ErrDisconnected    = errors.New("device disconnected")
	ErrDirNotEmpty     = errors.New("directory not empty")
	ErrInvalidArgument = errors.New("invalid argument")
	ErrMalformed       = errors.New("malformed response")
	ErrStorageFull     = errors.New("storage full")
	ErrAlreadyExists   = errors.New("already exists")
)

// Transport moves raw MTP containers over a bulk pipe pair.
type Transport interface {
	// Read must return at least one byte unless it returns an error. It may
	// return fewer bytes than len(p). Implementations must use one USB bulk
	// transfer per call so that container boundaries are not lost.
	Read(ctx context.Context, p []byte) (int, error)
	// Write must send all of p before returning.
	Write(ctx context.Context, p []byte) error
	Close() error
}

// ResponseError is a non-OK MTP response code. Its Error string includes the
// operation and response code; Unwrap maps common codes to sentinel errors.
type ResponseError struct {
	Op   uint16
	Code uint16
}

func (e *ResponseError) Error() string {
	return fmt.Sprintf("mtp: operation 0x%04x failed: 0x%04x (%s)", e.Op, e.Code, responseName(e.Code))
}

func (e *ResponseError) Unwrap() error { return classifyResponse(e.Code) }

func classifyResponse(code uint16) error {
	switch code {
	case 0x2008, 0x2009, 0x2015, 0x201a:
		// InvalidStorageID, InvalidObjectHandle, NoValidObjectInfo,
		// InvalidParentObject.
		return ErrNotFound
	case 0x200d, 0x200e, 0x200f:
		// ObjectWriteProtected, StoreReadOnly, AccessDenied.
		return ErrPermission
	case 0x2019, 0x201e:
		// DeviceBusy, SessionAlreadyOpen.
		return ErrDeviceBusy
	case 0x2005, 0x2006, 0x200b, 0x2014:
		// OperationNotSupported, ParameterNotSupported,
		// InvalidObjectFormatCode, SpecificationByFormatUnsupported.
		return ErrUnsupported
	case 0x200c:
		// StoreFull.
		return ErrStorageFull
	case 0x2003:
		// SessionNotOpen.
		return ErrDisconnected
	case 0x201d:
		// InvalidParameter.
		return ErrInvalidArgument
	case 0x201f:
		// TransactionCancelled.
		return ErrTimeout
	default:
		return nil
	}
}

func responseName(code uint16) string {
	switch code {
	case 0x2001:
		return "OK"
	case 0x2002:
		return "GeneralError"
	case 0x2003:
		return "SessionNotOpen"
	case 0x2004:
		return "InvalidTransactionID"
	case 0x2005:
		return "OperationNotSupported"
	case 0x2006:
		return "ParameterNotSupported"
	case 0x2007:
		return "IncompleteTransfer"
	case 0x2008:
		return "InvalidStorageID"
	case 0x2009:
		return "InvalidObjectHandle"
	case 0x200a:
		return "DevicePropNotSupported"
	case 0x200b:
		return "InvalidObjectFormatCode"
	case 0x200c:
		return "StoreFull"
	case 0x200d:
		return "ObjectWriteProtected"
	case 0x200e:
		return "StoreReadOnly"
	case 0x200f:
		return "AccessDenied"
	case 0x2010:
		return "NoThumbnailPresent"
	case 0x2012:
		return "PartialDeletion"
	case 0x2013:
		return "StoreNotAvailable"
	case 0x2014:
		return "SpecificationByFormatUnsupported"
	case 0x2015:
		return "NoValidObjectInfo"
	case 0x2016:
		return "InvalidCodeFormat"
	case 0x2017:
		return "UnknownVendorCode"
	case 0x2018:
		return "CaptureAlreadyTerminated"
	case 0x2019:
		return "DeviceBusy"
	case 0x201a:
		return "InvalidParentObject"
	case 0x201b:
		return "InvalidDevicePropFormat"
	case 0x201c:
		return "InvalidDevicePropValue"
	case 0x201d:
		return "InvalidParameter"
	case 0x201e:
		return "SessionAlreadyOpen"
	case 0x201f:
		return "TransactionCancelled"
	case 0x2020:
		return "SpecificationOfDestinationUnsupported"
	default:
		return "Unknown"
	}
}
