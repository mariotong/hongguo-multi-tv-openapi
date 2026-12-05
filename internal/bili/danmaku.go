package bili

import (
	"encoding/binary"
	"errors"
	"time"
)

var (
	errProtoTruncated = errors.New("bili: protobuf truncated")
	errProtoWireType  = errors.New("bili: unsupported protobuf wire type")
)

type protoReader struct {
	buf []byte
	pos int
}

func (r *protoReader) eof() bool { return r.pos >= len(r.buf) }

func (r *protoReader) readVarint() (uint64, error) {
	if r.pos >= len(r.buf) {
		return 0, errProtoTruncated
	}
	v, n := binary.Uvarint(r.buf[r.pos:])
	if n <= 0 {
		return 0, errProtoTruncated
	}
	r.pos += n
	return v, nil
}

func (r *protoReader) readTag() (field int, wire int, ok bool, err error) {
	if r.eof() {
		return 0, 0, false, nil
	}
	tag, err := r.readVarint()
	if err != nil {
		return 0, 0, false, err
	}
	return int(tag >> 3), int(tag & 0x7), true, nil
}

func (r *protoReader) readBytes() ([]byte, error) {
	n, err := r.readVarint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(r.buf)-r.pos) {
		return nil, errProtoTruncated
	}
	end := r.pos + int(n)
	s := r.buf[r.pos:end]
	r.pos = end
	return s, nil
}

func (r *protoReader) skip(wire int) error {
	switch wire {
	case 0:
		_, err := r.readVarint()
		return err
	case 1:
		if len(r.buf)-r.pos < 8 {
			return errProtoTruncated
		}
		r.pos += 8
		return nil
	case 2:
		_, err := r.readBytes()
		return err
	case 5:
		if len(r.buf)-r.pos < 4 {
			return errProtoTruncated
		}
		r.pos += 4
		return nil
	default:
		return errProtoWireType
	}
}

// ParseDanmakuSeg decodes a Bilibili DmSegMobileReply protobuf binary from
// /x/v2/dm/web/seg.so without external protobuf dependencies.
//
// Wire layout:
//
//	message DmSegMobileReply { repeated DanmakuElem elems = 1; }
//	message DanmakuElem {
//	  int64  id       = 1;
//	  int32  progress = 2; // milliseconds
//	  int32  mode     = 3;
//	  int32  fontsize = 4;
//	  uint32 color    = 5; // 0xRRGGBB
//	  string midHash  = 6;
//	  string content  = 7;
//	  int64  ctime    = 8;
//	  int32  weight   = 9;
//	}
func ParseDanmakuSeg(data []byte, limit int) []Danmaku {
	if len(data) == 0 {
		return nil
	}
	var out []Danmaku
	r := protoReader{buf: data}
	for !r.eof() {
		field, wire, ok, err := r.readTag()
		if err != nil || !ok {
			break
		}
		if field == 1 && wire == 2 {
			if limit > 0 && len(out) >= limit {
				break
			}
			raw, err := r.readBytes()
			if err != nil {
				break
			}
			if dm, ok := parseDanmakuElem(raw); ok {
				out = append(out, dm)
			}
		} else {
			if err := r.skip(wire); err != nil {
				break
			}
		}
	}
	return out
}

func parseDanmakuElem(raw []byte) (Danmaku, bool) {
	dm := Danmaku{
		Mode:  1,
		Color: 0xFFFFFF,
	}
	r := protoReader{buf: raw}
	for !r.eof() {
		field, wire, ok, err := r.readTag()
		if err != nil || !ok {
			break
		}
		switch field {
		case 1: // id
			if wire == 0 {
				if v, err := r.readVarint(); err == nil {
					dm.ID = int64(v)
				} else {
					return Danmaku{}, false
				}
			} else if err := r.skip(wire); err != nil {
				return Danmaku{}, false
			}
		case 2: // progress (ms)
			if wire == 0 {
				if v, err := r.readVarint(); err == nil {
					ms := int32(v)
					if ms < 0 {
						ms = 0
					}
					dm.At = time.Duration(ms) * time.Millisecond
				} else {
					return Danmaku{}, false
				}
			} else if err := r.skip(wire); err != nil {
				return Danmaku{}, false
			}
		case 3: // mode
			if wire == 0 {
				if v, err := r.readVarint(); err == nil {
					dm.Mode = int(int32(v))
				} else {
					return Danmaku{}, false
				}
			} else if err := r.skip(wire); err != nil {
				return Danmaku{}, false
			}
		case 5: // color
			if wire == 0 {
				if v, err := r.readVarint(); err == nil {
					dm.Color = uint32(v)
				} else {
					return Danmaku{}, false
				}
			} else if err := r.skip(wire); err != nil {
				return Danmaku{}, false
			}
		case 7: // content
			if wire == 2 {
				if b, err := r.readBytes(); err == nil {
					dm.Text = string(b)
				} else {
					return Danmaku{}, false
				}
			} else if err := r.skip(wire); err != nil {
				return Danmaku{}, false
			}
		default:
			if err := r.skip(wire); err != nil {
				return Danmaku{}, false
			}
		}
	}
	if dm.Text == "" {
		return Danmaku{}, false
	}
	// Normalize reverse-scrolling mode 6 to regular scroll, and clamp malformed
	// out-of-range colors (e.g. 255255255) back to white.
	if dm.Mode == 6 {
		dm.Mode = 1
	}
	if dm.Color > 0xFFFFFF {
		dm.Color = 0xFFFFFF
	}
	return dm, true
}
