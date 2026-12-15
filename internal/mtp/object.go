package mtp

import (
	"fmt"
	"strings"
	"time"
)

const (
	ObjectFormatUndefined   uint16 = 0x3000
	ObjectFormatAssociation uint16 = 0x3001

	AssociationTypeGenericFolder uint16 = 0x0001
)

// DeviceInfo is the subset of GetDeviceInfo needed by gomtp.
type DeviceInfo struct {
	VendorExtensionDesc string
	Manufacturer        string
	Model               string
	DeviceVersion       string
	SerialNumber        string
	OperationsSupported []uint16
	EventsSupported     []uint16
	ImageFormats        []uint16
	CaptureFormats      []uint16
	DeviceProperties    []uint16
	FunctionalMode      uint16
	StandardVersion     uint16
	VendorExtensionID   uint32
	VendorExtensionVer  uint16
}

// StorageInfo mirrors the MTP StorageInfo dataset.
type StorageInfo struct {
	StorageType      uint16
	FilesystemType   uint16
	AccessCapability uint16
	MaxCapacity      uint64
	FreeSpace        uint64
	FreeSpaceImages  uint32
	Description      string
	VolumeLabel      string
}

// ObjectInfo mirrors the MTP ObjectInfo dataset.
type ObjectInfo struct {
	StorageID            uint32
	ObjectFormat         uint16
	ProtectionStatus     uint16
	ObjectCompressedSize uint64
	ThumbFormat          uint16
	ThumbCompressedSize  uint32
	ThumbPixWidth        uint32
	ThumbPixHeight       uint32
	ImagePixWidth        uint32
	ImagePixHeight       uint32
	ImageBitDepth        uint32
	ParentObject         uint32
	AssociationType      uint16
	AssociationDesc      uint32
	SequenceNumber       uint32
	Filename             string
	CaptureDate          time.Time
	ModificationDate     time.Time
	Keywords             string
}

func (o *ObjectInfo) IsDir() bool {
	return o.ObjectFormat == ObjectFormatAssociation
}

func encodeObjectInfo(oi *ObjectInfo) ([]byte, error) {
	if oi == nil {
		return nil, fmt.Errorf("%w: nil object info", ErrMalformed)
	}
	if oi.ObjectCompressedSize > 0xffffffff {
		return nil, fmt.Errorf("%w: object larger than 4 GiB", ErrUnsupported)
	}
	var e encoder
	e.u32(oi.StorageID)
	e.u16(oi.ObjectFormat)
	e.u16(oi.ProtectionStatus)
	e.u32(uint32(oi.ObjectCompressedSize))
	e.u16(oi.ThumbFormat)
	e.u32(oi.ThumbCompressedSize)
	e.u32(oi.ThumbPixWidth)
	e.u32(oi.ThumbPixHeight)
	e.u32(oi.ImagePixWidth)
	e.u32(oi.ImagePixHeight)
	e.u32(oi.ImageBitDepth)
	e.u32(oi.ParentObject)
	e.u16(oi.AssociationType)
	e.u32(oi.AssociationDesc)
	e.u32(oi.SequenceNumber)
	if err := e.str(oi.Filename); err != nil {
		return nil, err
	}
	if err := e.str(formatMTPTime(oi.CaptureDate)); err != nil {
		return nil, err
	}
	if err := e.str(formatMTPTime(oi.ModificationDate)); err != nil {
		return nil, err
	}
	if err := e.str(oi.Keywords); err != nil {
		return nil, err
	}
	return e.buf, nil
}

func decodeDeviceInfo(b []byte) (*DeviceInfo, error) {
	d := decoder{b: b}
	info := &DeviceInfo{}
	info.StandardVersion = d.u16()
	info.VendorExtensionID = d.u32()
	info.VendorExtensionVer = d.u16()
	info.VendorExtensionDesc = d.str()
	info.FunctionalMode = d.u16()
	info.OperationsSupported = decodeUint16Array(&d)
	info.EventsSupported = decodeUint16Array(&d)
	info.DeviceProperties = decodeUint16Array(&d)
	info.CaptureFormats = decodeUint16Array(&d)
	info.ImageFormats = decodeUint16Array(&d)
	info.Manufacturer = d.str()
	info.Model = d.str()
	info.DeviceVersion = d.str()
	info.SerialNumber = d.str()
	if err := d.done(); err != nil {
		return nil, err
	}
	return info, nil
}

func decodeStorageInfo(b []byte) (*StorageInfo, error) {
	d := decoder{b: b}
	si := &StorageInfo{}
	si.StorageType = d.u16()
	si.FilesystemType = d.u16()
	si.AccessCapability = d.u16()
	si.MaxCapacity = d.u64()
	si.FreeSpace = d.u64()
	si.FreeSpaceImages = d.u32()
	si.Description = d.str()
	if d.remaining() > 0 {
		si.VolumeLabel = d.str()
	}
	if err := d.done(); err != nil {
		return nil, err
	}
	return si, nil
}

func decodeObjectInfo(b []byte) (*ObjectInfo, error) {
	d := decoder{b: b}
	oi := &ObjectInfo{}
	oi.StorageID = d.u32()
	oi.ObjectFormat = d.u16()
	oi.ProtectionStatus = d.u16()
	oi.ObjectCompressedSize = uint64(d.u32())
	oi.ThumbFormat = d.u16()
	oi.ThumbCompressedSize = d.u32()
	oi.ThumbPixWidth = d.u32()
	oi.ThumbPixHeight = d.u32()
	oi.ImagePixWidth = d.u32()
	oi.ImagePixHeight = d.u32()
	oi.ImageBitDepth = d.u32()
	oi.ParentObject = d.u32()
	oi.AssociationType = d.u16()
	oi.AssociationDesc = d.u32()
	oi.SequenceNumber = d.u32()
	oi.Filename = d.str()
	oi.CaptureDate = parseMTPTime(d.str())
	oi.ModificationDate = parseMTPTime(d.str())
	// Keywords are optional on some older devices.
	if d.remaining() > 0 {
		oi.Keywords = d.str()
	}
	if err := d.done(); err != nil {
		return nil, err
	}
	return oi, nil
}

func formatMTPTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("20060102T150405")
}

// parseMTPTime parses PTP/MTP timestamp strings of the form
// "YYYYMMDDThhmmss" with an optional fractional part (".sss") and optional
// timezone suffix ("Z" or "+hhmm"/"+hh:mm"/"-hhmm"/"-hh:mm"). Timestamps without
// a timezone are interpreted as UTC. The result is always normalized to UTC;
// malformed input returns the zero time.
func parseMTPTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if len(s) < 15 {
		return time.Time{}
	}
	base, err := time.Parse("20060102T150405", s[:15])
	if err != nil {
		return time.Time{}
	}
	rest := s[15:]
	nano := 0
	if strings.HasPrefix(rest, ".") {
		rest = rest[1:]
		digits := 0
		frac := 0
		for digits < len(rest) && rest[digits] >= '0' && rest[digits] <= '9' {
			if digits < 9 {
				frac = frac*10 + int(rest[digits]-'0')
			}
			digits++
		}
		if digits == 0 {
			return time.Time{}
		}
		for i := digits; i < 9; i++ {
			frac *= 10
		}
		nano = frac
		rest = rest[digits:]
	}
	offset := 0
	switch {
	case rest == "" || rest == "Z" || rest == "z":
	case len(rest) == 5 || len(rest) == 6:
		sign := 1
		if rest[0] == '-' {
			sign = -1
		} else if rest[0] != '+' {
			return time.Time{}
		}
		tz := rest[1:]
		if len(tz) == 5 && tz[2] == ':' {
			tz = tz[:2] + tz[3:]
		}
		if len(tz) != 4 {
			return time.Time{}
		}
		hh, okH := parseTwoDigits(tz[:2])
		mm, okM := parseTwoDigits(tz[2:])
		if !okH || !okM || hh > 23 || mm > 59 {
			return time.Time{}
		}
		offset = sign * (hh*3600 + mm*60)
	default:
		return time.Time{}
	}
	loc := time.UTC
	if offset != 0 {
		loc = time.FixedZone("", offset)
	}
	return time.Date(base.Year(), base.Month(), base.Day(), base.Hour(), base.Minute(), base.Second(), nano, loc).UTC()
}

func parseTwoDigits(s string) (int, bool) {
	if len(s) != 2 || s[0] < '0' || s[0] > '9' || s[1] < '0' || s[1] > '9' {
		return 0, false
	}
	return int(s[0]-'0')*10 + int(s[1]-'0'), true
}

func (d *decoder) done() error { return d.err }
