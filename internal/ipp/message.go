// Package ipp implements the small subset of the Internet Printing Protocol
// (RFC 8010 / RFC 8011) needed to drive an IPP Everywhere printer:
// message encoding/decoding and a few operations.
package ipp

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Operation codes.
const (
	OpPrintJob             uint16 = 0x0002
	OpValidateJob          uint16 = 0x0004
	OpCancelJob            uint16 = 0x0008
	OpGetJobAttributes     uint16 = 0x0009
	OpGetJobs              uint16 = 0x000A
	OpGetPrinterAttributes uint16 = 0x000B
)

// Status codes (subset).
const (
	StatusOK                               uint16 = 0x0000
	StatusOKIgnoredOrSubstituted           uint16 = 0x0001
	StatusClientBadRequest                 uint16 = 0x0400
	StatusClientNotFound                   uint16 = 0x0406
	StatusClientDocumentFormatNotSupported uint16 = 0x040A
	StatusClientAttributesNotSupported     uint16 = 0x040B
	StatusServerInternalError              uint16 = 0x0500
	StatusServerOperationNotSupported      uint16 = 0x0501
	StatusServerServiceUnavailable         uint16 = 0x0502
	StatusServerTemporaryError             uint16 = 0x0505
	StatusServerBusy                       uint16 = 0x0507
)

// Delimiter (group) tags.
const (
	TagOperation   byte = 0x01
	TagJob         byte = 0x02
	TagEnd         byte = 0x03
	TagPrinter     byte = 0x04
	TagUnsupported byte = 0x05
)

// Value tags.
const (
	TagUnsupportedValue byte = 0x10
	TagUnknown          byte = 0x12
	TagNoValue          byte = 0x13
	TagInteger          byte = 0x21
	TagBoolean          byte = 0x22
	TagEnum             byte = 0x23
	TagOctetString      byte = 0x30
	TagDateTime         byte = 0x31
	TagResolution       byte = 0x32
	TagRange            byte = 0x33
	TagBeginCollection  byte = 0x34
	TagTextLang         byte = 0x35
	TagNameLang         byte = 0x36
	TagEndCollection    byte = 0x37
	TagText             byte = 0x41
	TagName             byte = 0x42
	TagKeyword          byte = 0x44
	TagURI              byte = 0x45
	TagURIScheme        byte = 0x46
	TagCharset          byte = 0x47
	TagLanguage         byte = 0x48
	TagMimeType         byte = 0x49
	TagMemberName       byte = 0x4A
)

// Range is an IPP rangeOfInteger.
type Range struct{ Lo, Hi int32 }

// Attribute is one IPP attribute. Values hold int32, bool, string, Range or []byte.
type Attribute struct {
	Name   string
	Tag    byte
	Values []any
}

// Group is an attribute group.
type Group struct {
	Tag   byte
	Attrs []Attribute
}

// Message is an IPP request or response (without the document data).
type Message struct {
	Major, Minor byte
	Code         uint16 // operation-id or status-code
	RequestID    uint32
	Groups       []Group
}

// NewRequest builds a request with the mandatory operation attributes.
func NewRequest(op uint16, reqID uint32) *Message {
	m := &Message{Major: 2, Minor: 0, Code: op, RequestID: reqID}
	m.Groups = []Group{{Tag: TagOperation, Attrs: []Attribute{
		{Name: "attributes-charset", Tag: TagCharset, Values: []any{"utf-8"}},
		{Name: "attributes-natural-language", Tag: TagLanguage, Values: []any{"fr"}},
	}}}
	return m
}

// Add appends an attribute to the last group with the given tag, creating it if needed.
func (m *Message) Add(group byte, a Attribute) {
	for i := range m.Groups {
		if m.Groups[i].Tag == group {
			m.Groups[i].Attrs = append(m.Groups[i].Attrs, a)
			return
		}
	}
	m.Groups = append(m.Groups, Group{Tag: group, Attrs: []Attribute{a}})
}

// Attrs returns a flat name->attribute map of all groups with the given tag.
func (m *Message) Attrs(group byte) map[string]Attribute {
	out := map[string]Attribute{}
	for _, g := range m.Groups {
		if g.Tag != group {
			continue
		}
		for _, a := range g.Attrs {
			out[a.Name] = a
		}
	}
	return out
}

// Encode writes the message (terminated by end-of-attributes tag).
func (m *Message) Encode(w io.Writer) error {
	bw := bufio.NewWriter(w)
	bw.WriteByte(m.Major)
	bw.WriteByte(m.Minor)
	binary.Write(bw, binary.BigEndian, m.Code)
	binary.Write(bw, binary.BigEndian, m.RequestID)
	for _, g := range m.Groups {
		bw.WriteByte(g.Tag)
		for _, a := range g.Attrs {
			if err := encodeAttr(bw, a); err != nil {
				return err
			}
		}
	}
	bw.WriteByte(TagEnd)
	return bw.Flush()
}

func encodeAttr(w *bufio.Writer, a Attribute) error {
	if len(a.Values) == 0 {
		return writeTLV(w, TagNoValue, a.Name, nil)
	}
	for i, v := range a.Values {
		name := ""
		if i == 0 {
			name = a.Name
		}
		var b []byte
		switch x := v.(type) {
		case int32:
			b = binary.BigEndian.AppendUint32(nil, uint32(x))
		case int:
			b = binary.BigEndian.AppendUint32(nil, uint32(int32(x)))
		case bool:
			if x {
				b = []byte{1}
			} else {
				b = []byte{0}
			}
		case string:
			b = []byte(x)
		case []byte:
			b = x
		case Range:
			b = binary.BigEndian.AppendUint32(nil, uint32(x.Lo))
			b = binary.BigEndian.AppendUint32(b, uint32(x.Hi))
		default:
			return fmt.Errorf("ipp: unsupported value type %T for %s", v, a.Name)
		}
		if err := writeTLV(w, a.Tag, name, b); err != nil {
			return err
		}
	}
	return nil
}

func writeTLV(w *bufio.Writer, tag byte, name string, val []byte) error {
	if len(name) > 0xFFFF || len(val) > 0xFFFF {
		return errors.New("ipp: attribute too long")
	}
	w.WriteByte(tag)
	binary.Write(w, binary.BigEndian, uint16(len(name)))
	w.WriteString(name)
	binary.Write(w, binary.BigEndian, uint16(len(val)))
	w.Write(val)
	return nil
}

// Decode reads a message up to and including the end-of-attributes tag.
// Anything after it (document data) is left unread in r.
// Collections are skipped (not needed by this application).
func Decode(r io.Reader) (*Message, error) {
	br, ok := r.(io.ByteReader)
	if !ok {
		return nil, errors.New("ipp: Decode needs an io.ByteReader")
	}
	rd := r
	var hdr [8]byte
	if _, err := io.ReadFull(rd, hdr[:]); err != nil {
		return nil, fmt.Errorf("ipp: header: %w", err)
	}
	m := &Message{
		Major:     hdr[0],
		Minor:     hdr[1],
		Code:      binary.BigEndian.Uint16(hdr[2:4]),
		RequestID: binary.BigEndian.Uint32(hdr[4:8]),
	}
	var cur *Group
	var last *Attribute
	depth := 0
	for {
		tag, err := br.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("ipp: tag: %w", err)
		}
		if tag == TagEnd && depth == 0 {
			return m, nil
		}
		if tag < 0x10 { // delimiter
			if depth != 0 {
				return nil, errors.New("ipp: unterminated collection")
			}
			m.Groups = append(m.Groups, Group{Tag: tag})
			cur = &m.Groups[len(m.Groups)-1]
			last = nil
			continue
		}
		name, err := readLV(rd)
		if err != nil {
			return nil, err
		}
		val, err := readLV(rd)
		if err != nil {
			return nil, err
		}
		if cur == nil {
			return nil, errors.New("ipp: attribute outside group")
		}
		switch {
		case tag == TagBeginCollection:
			if depth == 0 && len(name) > 0 {
				// keep the attribute name, without values
				cur.Attrs = append(cur.Attrs, Attribute{Name: string(name), Tag: tag})
				last = &cur.Attrs[len(cur.Attrs)-1]
			}
			depth++
			if depth > 8 {
				return nil, errors.New("ipp: collection too deep")
			}
			continue
		case tag == TagEndCollection:
			if depth == 0 {
				return nil, errors.New("ipp: unexpected end of collection")
			}
			depth--
			continue
		case depth > 0:
			continue // member of a collection: skipped
		}
		v := decodeValue(tag, val)
		if len(name) > 0 {
			cur.Attrs = append(cur.Attrs, Attribute{Name: string(name), Tag: tag})
			last = &cur.Attrs[len(cur.Attrs)-1]
		} else if last == nil {
			return nil, errors.New("ipp: additional value without attribute")
		}
		if v != nil {
			last.Values = append(last.Values, v)
		}
	}
}

func readLV(r io.Reader) ([]byte, error) {
	var l [2]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, fmt.Errorf("ipp: length: %w", err)
	}
	n := binary.BigEndian.Uint16(l[:])
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, fmt.Errorf("ipp: value: %w", err)
	}
	return b, nil
}

func decodeValue(tag byte, b []byte) any {
	switch tag {
	case TagInteger, TagEnum:
		if len(b) != 4 {
			return nil
		}
		return int32(binary.BigEndian.Uint32(b))
	case TagBoolean:
		if len(b) != 1 {
			return nil
		}
		return b[0] != 0
	case TagRange:
		if len(b) != 8 {
			return nil
		}
		return Range{int32(binary.BigEndian.Uint32(b[:4])), int32(binary.BigEndian.Uint32(b[4:]))}
	case TagUnsupportedValue, TagUnknown, TagNoValue:
		return nil
	case TagOctetString, TagDateTime, TagResolution:
		return append([]byte(nil), b...)
	case TagTextLang, TagNameLang:
		// lang-length, lang, text-length, text
		if len(b) < 2 {
			return nil
		}
		ll := int(binary.BigEndian.Uint16(b))
		if len(b) < 2+ll+2 {
			return nil
		}
		rest := b[2+ll:]
		tl := int(binary.BigEndian.Uint16(rest))
		if len(rest) < 2+tl {
			return nil
		}
		return string(rest[2 : 2+tl])
	default:
		return string(b)
	}
}

// Helpers to read typed values from an attribute map.

func (a Attribute) Strings() []string {
	var out []string
	for _, v := range a.Values {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (a Attribute) Ints() []int32 {
	var out []int32
	for _, v := range a.Values {
		if i, ok := v.(int32); ok {
			out = append(out, i)
		}
	}
	return out
}

func (a Attribute) String() string {
	if s := a.Strings(); len(s) > 0 {
		return s[0]
	}
	return ""
}

func (a Attribute) Int() (int32, bool) {
	if i := a.Ints(); len(i) > 0 {
		return i[0], true
	}
	return 0, false
}
