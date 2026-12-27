// Package wire defines Tessera's simple network protocol.
//
// Every message is a frame: a four byte big-endian length followed by the
// payload. A client sends a request frame whose first byte is the kind ('Q'
// for a query, 'X' to disconnect) followed by the SQL text. The server
// answers with a sequence of frames and ends with a 'Z' (ready) frame:
//
//	'T' row description: uint16 count, then per column a length-prefixed name
//	    and a length-prefixed type name
//	'D' data row: uint16 count, then per value a null flag and, when not null,
//	    a length-prefixed text encoding
//	'C' command complete: the command tag
//	'E' error: the message
//	'Z' ready
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Message kinds.
const (
	KindQuery byte = 'Q'
	KindQuit  byte = 'X'

	KindRowDescription byte = 'T'
	KindDataRow        byte = 'D'
	KindCommand        byte = 'C'
	KindError          byte = 'E'
	KindReady          byte = 'Z'
)

// MaxFrameSize bounds a single frame, so that a corrupt length cannot make a
// peer allocate unbounded memory.
const MaxFrameSize = 64 << 20

// Column is a column of a row description.
type Column struct {
	Name string
	Type string
}

// WriteFrame writes one frame.
func WriteFrame(w io.Writer, payload []byte) error {
	if len(payload) > MaxFrameSize {
		return errors.New("wire: frame is too large")
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > MaxFrameSize {
		return nil, fmt.Errorf("wire: frame of %d bytes exceeds the limit", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// EncodeQuery builds a request frame.
func EncodeQuery(sql string) []byte {
	return append([]byte{KindQuery}, sql...)
}

// DecodeRequest splits a request frame into its kind and text.
func DecodeRequest(payload []byte) (byte, string, error) {
	if len(payload) == 0 {
		return 0, "", errors.New("wire: empty request")
	}
	return payload[0], string(payload[1:]), nil
}

func appendString(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
}

func readString(src []byte) (string, []byte, error) {
	if len(src) < 2 {
		return "", nil, errors.New("wire: truncated string")
	}
	n := int(binary.BigEndian.Uint16(src))
	if len(src) < 2+n {
		return "", nil, errors.New("wire: truncated string")
	}
	return string(src[2 : 2+n]), src[2+n:], nil
}

// EncodeRowDescription builds a 'T' frame.
func EncodeRowDescription(cols []Column) []byte {
	out := []byte{KindRowDescription}
	out = binary.BigEndian.AppendUint16(out, uint16(len(cols)))
	for _, c := range cols {
		out = appendString(out, c.Name)
		out = appendString(out, c.Type)
	}
	return out
}

// DecodeRowDescription parses a 'T' frame.
func DecodeRowDescription(payload []byte) ([]Column, error) {
	if len(payload) < 3 || payload[0] != KindRowDescription {
		return nil, errors.New("wire: not a row description")
	}
	n := int(binary.BigEndian.Uint16(payload[1:]))
	rest := payload[3:]
	cols := make([]Column, 0, n)
	for i := 0; i < n; i++ {
		var name, typ string
		var err error
		if name, rest, err = readString(rest); err != nil {
			return nil, err
		}
		if typ, rest, err = readString(rest); err != nil {
			return nil, err
		}
		cols = append(cols, Column{Name: name, Type: typ})
	}
	return cols, nil
}

// EncodeDataRow builds a 'D' frame. A nil value is NULL.
func EncodeDataRow(values []*string) []byte {
	out := []byte{KindDataRow}
	out = binary.BigEndian.AppendUint16(out, uint16(len(values)))
	for _, v := range values {
		if v == nil {
			out = append(out, 1)
			continue
		}
		out = append(out, 0)
		out = binary.BigEndian.AppendUint32(out, uint32(len(*v)))
		out = append(out, *v...)
	}
	return out
}

// DecodeDataRow parses a 'D' frame. A nil element is NULL.
func DecodeDataRow(payload []byte) ([]*string, error) {
	if len(payload) < 3 || payload[0] != KindDataRow {
		return nil, errors.New("wire: not a data row")
	}
	n := int(binary.BigEndian.Uint16(payload[1:]))
	rest := payload[3:]
	out := make([]*string, 0, n)
	for i := 0; i < n; i++ {
		if len(rest) < 1 {
			return nil, errors.New("wire: truncated row")
		}
		if rest[0] == 1 {
			out = append(out, nil)
			rest = rest[1:]
			continue
		}
		if len(rest) < 5 {
			return nil, errors.New("wire: truncated row")
		}
		size := int(binary.BigEndian.Uint32(rest[1:]))
		if len(rest) < 5+size {
			return nil, errors.New("wire: truncated row")
		}
		s := string(rest[5 : 5+size])
		out = append(out, &s)
		rest = rest[5+size:]
	}
	return out, nil
}

// EncodeText builds a text frame of the given kind ('C' or 'E').
func EncodeText(kind byte, text string) []byte {
	return append([]byte{kind}, text...)
}

// DecodeText parses a text frame.
func DecodeText(payload []byte) (byte, string, error) {
	if len(payload) == 0 {
		return 0, "", errors.New("wire: empty frame")
	}
	return payload[0], string(payload[1:]), nil
}

// Ready is the payload of the final frame of a response.
var Ready = []byte{KindReady}
