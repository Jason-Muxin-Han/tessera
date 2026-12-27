// Package codec implements Tessera's two binary encodings:
//
//   - an order-preserving key encoding used by B+tree indexes, whose byte
//     order is identical to types.Compare, and
//   - a compact row encoding used for heap tuples.
package codec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

// ErrCorrupt is returned when a buffer cannot be decoded.
var ErrCorrupt = errors.New("codec: corrupt encoding")

// TagOverflow marks a row column whose bytes live in an overflow page chain.
// It is reserved here so that the heap layer and the codec agree on it; the
// codec itself never produces it.
const TagOverflow byte = 0xFE

// Key tags, ordered so that memcmp on encoded keys matches types.Compare.
const (
	keyTagNull = iota
	keyTagBool
	keyTagInt
	keyTagFloat
	keyTagTimestamp
	keyTagDate
	keyTagString
	keyTagBytes
)

// AppendKey appends an order-preserving encoding of v to dst.
//
// Integers are stored sign-flipped in big-endian, floats are mapped onto an
// unsigned domain that preserves ordering, and variable-length bytes escape
// 0x00 as 0x00 0xFF and terminate with 0x00 0x00. Because every field is
// self-delimiting, encoded fields can be concatenated to form composite keys.
func AppendKey(dst []byte, v types.Value) []byte {
	switch v.T {
	case types.TypeNull:
		return append(dst, keyTagNull)
	case types.TypeBool:
		b := byte(0)
		if v.I != 0 {
			b = 1
		}
		return append(dst, keyTagBool, b)
	case types.TypeInt:
		return appendIntKey(append(dst, keyTagInt), v.I)
	case types.TypeTimestamp:
		return appendIntKey(append(dst, keyTagTimestamp), v.I)
	case types.TypeDate:
		return appendIntKey(append(dst, keyTagDate), v.I)
	case types.TypeFloat:
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], floatKeyBits(v.F))
		return append(append(dst, keyTagFloat), buf[:]...)
	case types.TypeString:
		return appendBytesKey(append(dst, keyTagString), []byte(v.S))
	case types.TypeBytes:
		return appendBytesKey(append(dst, keyTagBytes), v.B)
	}
	return append(dst, keyTagNull)
}

// AppendKeyTuple appends every value of a composite key.
func AppendKeyTuple(dst []byte, vals []types.Value) []byte {
	for _, v := range vals {
		dst = AppendKey(dst, v)
	}
	return dst
}

// AppendRID appends a big-endian row identifier, making index entries unique
// and giving duplicates of the same key a stable order.
func AppendRID(dst []byte, rid uint64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], rid)
	return append(dst, buf[:]...)
}

func appendIntKey(dst []byte, i int64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(i)^(1<<63))
	return append(dst, buf[:]...)
}

// floatKeyBits maps a float onto uint64 preserving order: negatives are bit
// inverted, non-negatives get the sign bit set. -0 becomes +0 and every NaN
// becomes one canonical NaN so that key order and types.Compare agree.
func floatKeyBits(f float64) uint64 {
	if math.IsNaN(f) {
		return 0x7ff8000000000001 | (1 << 63)
	}
	bits := math.Float64bits(f)
	if f == 0 {
		bits = 0
	}
	if f < 0 {
		return ^bits
	}
	return bits | (1 << 63)
}

func appendBytesKey(dst []byte, b []byte) []byte {
	for _, c := range b {
		if c == 0x00 {
			dst = append(dst, 0x00, 0xFF)
		} else {
			dst = append(dst, c)
		}
	}
	return append(dst, 0x00, 0x00)
}

// AppendValue appends the compact row encoding of a single column.
func AppendValue(dst []byte, v types.Value) []byte {
	switch v.T {
	case types.TypeNull:
		return append(dst, byte(types.TypeNull))
	case types.TypeBool:
		b := byte(0)
		if v.I != 0 {
			b = 1
		}
		return append(dst, byte(types.TypeBool), b)
	case types.TypeInt, types.TypeTimestamp, types.TypeDate:
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(v.I))
		return append(append(dst, byte(v.T)), buf[:]...)
	case types.TypeFloat:
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], math.Float64bits(v.F))
		return append(append(dst, byte(types.TypeFloat)), buf[:]...)
	case types.TypeString:
		dst = append(dst, byte(types.TypeString))
		dst = binary.AppendUvarint(dst, uint64(len(v.S)))
		return append(dst, v.S...)
	case types.TypeBytes:
		dst = append(dst, byte(types.TypeBytes))
		dst = binary.AppendUvarint(dst, uint64(len(v.B)))
		return append(dst, v.B...)
	}
	return append(dst, byte(types.TypeNull))
}

// EncodeTuple encodes a whole row.
func EncodeTuple(dst []byte, vals []types.Value) []byte {
	for _, v := range vals {
		dst = AppendValue(dst, v)
	}
	return dst
}

// DecodeValue decodes one column and reports how many bytes it consumed.
// TagOverflow is rejected here; the heap layer handles it before calling.
func DecodeValue(src []byte) (types.Value, int, error) {
	if len(src) < 1 {
		return types.Value{}, 0, ErrCorrupt
	}
	tag := src[0]
	if tag == TagOverflow {
		return types.Value{}, 0, fmt.Errorf("codec: overflow column must be handled by the heap layer")
	}
	switch types.Type(tag) {
	case types.TypeNull:
		return types.Null(), 1, nil
	case types.TypeBool:
		if len(src) < 2 {
			return types.Value{}, 0, ErrCorrupt
		}
		return types.Bool(src[1] != 0), 2, nil
	case types.TypeInt, types.TypeTimestamp, types.TypeDate:
		if len(src) < 9 {
			return types.Value{}, 0, ErrCorrupt
		}
		i := int64(binary.LittleEndian.Uint64(src[1:9]))
		switch types.Type(tag) {
		case types.TypeInt:
			return types.Int(i), 9, nil
		case types.TypeTimestamp:
			return types.Timestamp(i), 9, nil
		default:
			return types.Date(i), 9, nil
		}
	case types.TypeFloat:
		if len(src) < 9 {
			return types.Value{}, 0, ErrCorrupt
		}
		return types.Float(math.Float64frombits(binary.LittleEndian.Uint64(src[1:9]))), 9, nil
	case types.TypeString, types.TypeBytes:
		n, k := binary.Uvarint(src[1:])
		if k <= 0 {
			return types.Value{}, 0, ErrCorrupt
		}
		end := 1 + k + int(n)
		if n > uint64(len(src)) || end > len(src) || end < 1+k {
			return types.Value{}, 0, ErrCorrupt
		}
		payload := src[1+k : end]
		if types.Type(tag) == types.TypeString {
			return types.Str(string(payload)), end, nil
		}
		b := make([]byte, len(payload))
		copy(b, payload)
		return types.Bytes(b), end, nil
	}
	return types.Value{}, 0, fmt.Errorf("codec: unknown column tag %d", tag)
}

// DecodeTuple decodes a row of inline columns.
func DecodeTuple(src []byte) ([]types.Value, error) {
	var out []types.Value
	for len(src) > 0 {
		v, n, err := DecodeValue(src)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
		src = src[n:]
	}
	return out, nil
}
