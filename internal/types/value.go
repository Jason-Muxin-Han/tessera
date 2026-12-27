// Package types defines the value model shared by every layer of Tessera:
// the storage engine, the SQL binder, the optimizer and the executor.
//
// A Value is a small, copyable struct rather than an interface so that the
// common scalar cases (integers, floats, booleans, timestamps) never allocate.
package types

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Type enumerates the logical types Tessera supports.
type Type uint8

const (
	TypeNull Type = iota
	TypeBool
	TypeInt
	TypeFloat
	TypeTimestamp
	TypeDate
	TypeString
	TypeBytes
)

var typeNames = [...]string{
	TypeNull:      "NULL",
	TypeBool:      "BOOLEAN",
	TypeInt:       "INTEGER",
	TypeFloat:     "FLOAT",
	TypeTimestamp: "TIMESTAMP",
	TypeDate:      "DATE",
	TypeString:    "TEXT",
	TypeBytes:     "BLOB",
}

func (t Type) String() string {
	if int(t) < len(typeNames) {
		return typeNames[t]
	}
	return fmt.Sprintf("UNKNOWN(%d)", uint8(t))
}

// IsNumeric reports whether values of this type participate in arithmetic.
func (t Type) IsNumeric() bool { return t == TypeInt || t == TypeFloat }

// ParseTypeName maps a SQL type name to a Tessera type. Length and precision
// modifiers (VARCHAR(64), CHAR(3)) are accepted and ignored.
func ParseTypeName(name string) (Type, error) {
	n := strings.ToUpper(strings.TrimSpace(name))
	if i := strings.IndexByte(n, '('); i >= 0 {
		n = strings.TrimSpace(n[:i])
	}
	switch n {
	case "INT", "INTEGER", "BIGINT", "SMALLINT", "TINYINT", "INT2", "INT4", "INT8", "SERIAL", "BIGSERIAL":
		return TypeInt, nil
	case "FLOAT", "REAL", "DOUBLE", "DOUBLE PRECISION", "FLOAT4", "FLOAT8":
		return TypeFloat, nil
	case "TEXT", "VARCHAR", "CHAR", "CHARACTER", "CHARACTER VARYING", "STRING":
		return TypeString, nil
	case "BLOB", "BYTEA", "BINARY", "VARBINARY":
		return TypeBytes, nil
	case "BOOL", "BOOLEAN":
		return TypeBool, nil
	case "TIMESTAMP", "DATETIME", "TIMESTAMPTZ", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITHOUT TIME ZONE":
		return TypeTimestamp, nil
	case "DATE":
		return TypeDate, nil
	case "NUMERIC", "DECIMAL":
		return TypeNull, fmt.Errorf("type %s is not supported: exact decimals are not implemented, use INTEGER or FLOAT", n)
	}
	return TypeNull, fmt.Errorf("unknown type %q", name)
}

// Value is an immutable database value. Exactly one of the payload fields is
// meaningful, selected by T:
//
//	T == TypeNull                       no payload
//	T == TypeBool                       I (0 or 1)
//	T == TypeInt                        I
//	T == TypeTimestamp                  I, microseconds since the Unix epoch (UTC)
//	T == TypeDate                       I, days since the Unix epoch (UTC)
//	T == TypeFloat                      F
//	T == TypeString                     S
//	T == TypeBytes                      B (owned by the Value; never mutate in place)
type Value struct {
	T Type
	I int64
	F float64
	S string
	B []byte
}

// Constructors.

func Null() Value { return Value{T: TypeNull} }
func Bool(b bool) Value {
	v := Value{T: TypeBool}
	if b {
		v.I = 1
	}
	return v
}
func Int(i int64) Value        { return Value{T: TypeInt, I: i} }
func Float(f float64) Value    { return Value{T: TypeFloat, F: f} }
func Str(s string) Value       { return Value{T: TypeString, S: s} }
func Bytes(b []byte) Value     { return Value{T: TypeBytes, B: b} }
func Timestamp(us int64) Value { return Value{T: TypeTimestamp, I: us} }
func Date(days int64) Value    { return Value{T: TypeDate, I: days} }

func (v Value) IsNull() bool { return v.T == TypeNull }
func (v Value) AsBool() bool { return v.T == TypeBool && v.I != 0 }
func (v Value) AsInt() int64 { return v.I }

// AsFloat returns the numeric value of an INTEGER or FLOAT value.
func (v Value) AsFloat() float64 {
	if v.T == TypeInt {
		return float64(v.I)
	}
	return v.F
}

// Clone returns a deep copy (only BLOB payloads can alias).
func (v Value) Clone() Value {
	if v.T == TypeBytes && v.B != nil {
		b := make([]byte, len(v.B))
		copy(b, v.B)
		v.B = b
	}
	return v
}

// Equal reports whether two values are equal under the engine-wide total order.
func (v Value) Equal(o Value) bool { return Compare(v, o) == 0 }

// typeRank orders types for the total order used by sorting and index keys.
// INTEGER and FLOAT have distinct ranks: a column never mixes them, and the
// split keeps the order identical to the byte order of codec.AppendKey.
// Cross-type numeric comparison is CompareNumeric's job.
func typeRank(t Type) int {
	switch t {
	case TypeNull:
		return 0
	case TypeBool:
		return 1
	case TypeInt:
		return 2
	case TypeFloat:
		return 3
	case TypeTimestamp:
		return 4
	case TypeDate:
		return 5
	case TypeString:
		return 6
	case TypeBytes:
		return 7
	}
	return 8
}

// Compare returns -1, 0 or +1 using the engine-wide total order
//
//	NULL < BOOLEAN < INTEGER < FLOAT < TIMESTAMP < DATE < TEXT < BLOB
//
// NaN sorts after every other float and compares equal to itself. This order is
// identical to the byte order produced by codec.AppendKey, which is what makes
// B+tree range scans and ORDER BY agree. Values of different types are ordered
// by type, so Compare must not be used for SQL comparisons between INTEGER and
// FLOAT; the binder inserts a cast so that operands always share a type.
func Compare(a, b Value) int {
	ra, rb := typeRank(a.T), typeRank(b.T)
	if ra != rb {
		if ra < rb {
			return -1
		}
		return 1
	}
	switch a.T {
	case TypeNull:
		return 0
	case TypeBool, TypeInt, TypeTimestamp, TypeDate:
		return cmpInt(a.I, b.I)
	case TypeFloat:
		return compareFloat(a.F, b.F)
	case TypeString:
		return strings.Compare(a.S, b.S)
	case TypeBytes:
		return bytes.Compare(a.B, b.B)
	}
	return 0
}

// CompareNumeric compares two numeric values by value, regardless of whether
// they are INTEGER or FLOAT. Non-numeric operands fall back to Compare.
func CompareNumeric(a, b Value) int {
	if !a.T.IsNumeric() || !b.T.IsNumeric() {
		return Compare(a, b)
	}
	return compareNumeric(a, b)
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func compareNumeric(a, b Value) int {
	if a.T == TypeInt && b.T == TypeInt {
		return cmpInt(a.I, b.I)
	}
	if a.T == TypeFloat && b.T == TypeFloat {
		return compareFloat(a.F, b.F)
	}
	if a.T == TypeInt {
		return compareIntFloat(a.I, b.F)
	}
	return -compareIntFloat(b.I, a.F)
}

func compareFloat(a, b float64) int {
	an, bn := math.IsNaN(a), math.IsNaN(b)
	switch {
	case an && bn:
		return 0
	case an:
		return 1
	case bn:
		return -1
	}
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// compareIntFloat compares an int64 with a float64 without losing precision.
func compareIntFloat(i int64, f float64) int {
	if math.IsNaN(f) {
		return -1
	}
	// Guard the conversion below against overflow.
	if f >= 9223372036854775808.0 {
		return -1
	}
	if f < -9223372036854775808.0 {
		return 1
	}
	fi := int64(f) // truncation toward zero
	if i < fi {
		return -1
	}
	if i > fi {
		return 1
	}
	rem := f - float64(fi)
	switch {
	case rem > 0:
		return -1
	case rem < 0:
		return 1
	}
	return 0
}

// Hash returns a 64-bit hash consistent with Equal: values that compare equal
// always hash equally. Used by hash joins, hash aggregation and DISTINCT.
func (v Value) Hash() uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	mix := func(b byte) {
		h ^= uint64(b)
		h *= prime64
	}
	mix8 := func(x uint64) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], x)
		for _, b := range buf {
			mix(b)
		}
	}
	mix(byte(v.T))
	switch v.T {
	case TypeNull:
	case TypeBool:
		mix(byte(v.I))
	case TypeInt, TypeTimestamp, TypeDate:
		mix8(uint64(v.I))
	case TypeFloat:
		// Canonicalise so that +0/-0 and all NaNs hash alike, matching Compare.
		f := v.F
		if f == 0 {
			f = 0
		}
		if math.IsNaN(f) {
			mix8(0x7ff8000000000001)
		} else {
			mix8(math.Float64bits(f))
		}
	case TypeString:
		for i := 0; i < len(v.S); i++ {
			mix(v.S[i])
		}
	case TypeBytes:
		for _, b := range v.B {
			mix(b)
		}
	}
	return h
}

// String renders the value as a SQL literal suitable for EXPLAIN output.
func (v Value) String() string {
	switch v.T {
	case TypeNull:
		return "NULL"
	case TypeBool:
		if v.I != 0 {
			return "TRUE"
		}
		return "FALSE"
	case TypeInt:
		return strconv.FormatInt(v.I, 10)
	case TypeFloat:
		return formatFloat(v.F)
	case TypeTimestamp:
		return "TIMESTAMP '" + v.Display() + "'"
	case TypeDate:
		return "DATE '" + v.Display() + "'"
	case TypeString:
		return "'" + strings.ReplaceAll(v.S, "'", "''") + "'"
	case TypeBytes:
		return "BLOB '" + hexString(v.B) + "'"
	}
	return "?"
}

// Display renders the value for query results and the wire protocol.
func (v Value) Display() string {
	switch v.T {
	case TypeNull:
		return "NULL"
	case TypeBool:
		if v.I != 0 {
			return "true"
		}
		return "false"
	case TypeInt:
		return strconv.FormatInt(v.I, 10)
	case TypeFloat:
		return formatFloat(v.F)
	case TypeTimestamp:
		t := time.UnixMicro(v.I).UTC()
		if v.I%1000000 == 0 {
			return t.Format("2006-01-02 15:04:05")
		}
		return t.Format("2006-01-02 15:04:05.999999")
	case TypeDate:
		return time.Unix(v.I*86400, 0).UTC().Format("2006-01-02")
	case TypeString:
		return v.S
	case TypeBytes:
		return hexString(v.B)
	}
	return "?"
}

func formatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(s, ".eEnI") {
		s += ".0"
	}
	return s
}

func hexString(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*2)
	for _, c := range b {
		out = append(out, digits[c>>4], digits[c&0x0f])
	}
	return string(out)
}

// ParseTimestamp converts a textual timestamp to microseconds since the epoch.
func ParseTimestamp(s string) (int64, error) {
	layouts := []string{
		"2006-01-02 15:04:05.999999",
		"2006-01-02T15:04:05.999999Z07:00",
		"2006-01-02T15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().UnixMicro(), nil
		}
	}
	return 0, fmt.Errorf("invalid timestamp %q", s)
}

// ParseDate converts a textual date to days since the epoch.
func ParseDate(s string) (int64, error) {
	t, err := time.Parse("2006-01-02", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("invalid date %q", s)
	}
	return t.UTC().Unix() / 86400, nil
}

// Coerce converts v to the requested type using the rules of an explicit
// CAST. It is also used by the binder for the few implicit casts Tessera
// performs (INTEGER <-> FLOAT).
func Coerce(v Value, to Type) (Value, error) {
	if v.T == TypeNull || v.T == to {
		return v, nil
	}
	switch to {
	case TypeBool:
		switch v.T {
		case TypeInt:
			return Bool(v.I != 0), nil
		case TypeString:
			switch strings.ToLower(strings.TrimSpace(v.S)) {
			case "true", "t", "1", "yes":
				return Bool(true), nil
			case "false", "f", "0", "no":
				return Bool(false), nil
			}
		}
	case TypeInt:
		switch v.T {
		case TypeBool:
			return Int(v.I), nil
		case TypeFloat:
			if math.IsNaN(v.F) || math.IsInf(v.F, 0) || v.F >= 9223372036854775808.0 || v.F < -9223372036854775808.0 {
				return Value{}, fmt.Errorf("cannot cast %s to INTEGER: out of range", v.Display())
			}
			return Int(int64(v.F)), nil
		case TypeString:
			i, err := strconv.ParseInt(strings.TrimSpace(v.S), 10, 64)
			if err != nil {
				return Value{}, fmt.Errorf("cannot cast %q to INTEGER", v.S)
			}
			return Int(i), nil
		case TypeTimestamp, TypeDate:
			return Int(v.I), nil
		}
	case TypeFloat:
		switch v.T {
		case TypeBool:
			return Float(float64(v.I)), nil
		case TypeInt:
			return Float(float64(v.I)), nil
		case TypeString:
			f, err := strconv.ParseFloat(strings.TrimSpace(v.S), 64)
			if err != nil {
				return Value{}, fmt.Errorf("cannot cast %q to FLOAT", v.S)
			}
			return Float(f), nil
		}
	case TypeString:
		return Str(v.Display()), nil
	case TypeBytes:
		if v.T == TypeString {
			return Bytes([]byte(v.S)), nil
		}
	case TypeTimestamp:
		switch v.T {
		case TypeInt:
			return Timestamp(v.I), nil
		case TypeString:
			us, err := ParseTimestamp(v.S)
			if err != nil {
				return Value{}, err
			}
			return Timestamp(us), nil
		case TypeDate:
			return Timestamp(v.I * 86400 * 1000000), nil
		}
	case TypeDate:
		switch v.T {
		case TypeInt:
			return Date(v.I), nil
		case TypeString:
			d, err := ParseDate(v.S)
			if err != nil {
				return Value{}, err
			}
			return Date(d), nil
		case TypeTimestamp:
			return Date(floorDiv(v.I, 86400*1000000)), nil
		}
	}
	return Value{}, fmt.Errorf("cannot cast %s to %s", v.T, to)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
