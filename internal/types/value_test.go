package types

import (
	"math"
	"testing"
)

func TestCompareTotalOrder(t *testing.T) {
	vals := []Value{
		Null(), Bool(false), Bool(true),
		Int(-5), Int(0), Int(7), Float(-5.5), Float(0), Float(3.25), Float(math.Inf(1)), Float(math.NaN()),
		Timestamp(1), Timestamp(2), Date(1), Date(2),
		Str(""), Str("a"), Str("a\x00"), Str("a\x00b"), Str("ab"), Str("b"),
		Bytes([]byte{}), Bytes([]byte{0}), Bytes([]byte{1}), Bytes([]byte{1, 0}),
	}
	for i, a := range vals {
		for j, b := range vals {
			got, want := Compare(a, b), Compare(b, a)
			if got != -want {
				t.Errorf("asymmetry at (%d,%d): cmp(a,b)=%d cmp(b,a)=%d", i, j, got, want)
			}
			if i == j && got != 0 {
				t.Errorf("reflexivity failed at %d", i)
			}
		}
	}
	// Transitivity on the sample.
	for _, a := range vals {
		for _, b := range vals {
			if Compare(a, b) > 0 {
				continue
			}
			for _, c := range vals {
				if Compare(b, c) <= 0 && Compare(a, c) > 0 {
					t.Errorf("transitivity violated: %v <= %v <= %v but %v > %v", a, b, c, a, c)
				}
			}
		}
	}
}

func TestCompareIntFloatPrecision(t *testing.T) {
	// 2^53+1 is not representable as a float64; the comparison must stay exact.
	big := int64(1) << 53
	if got := CompareNumeric(Int(big+1), Float(float64(big))); got != 1 {
		t.Errorf("Int(2^53+1) vs Float(2^53) = %d, want 1", got)
	}
	if got := CompareNumeric(Int(big), Float(float64(big)+2)); got != -1 {
		t.Errorf("Int(2^53) vs Float(2^53+2) = %d, want -1", got)
	}
	if got := CompareNumeric(Int(5), Float(5.5)); got != -1 {
		t.Errorf("Int(5) vs Float(5.5) = %d, want -1", got)
	}
	if got := CompareNumeric(Float(5.5), Int(5)); got != 1 {
		t.Errorf("Float(5.5) vs Int(5) = %d, want 1", got)
	}
	if got := CompareNumeric(Int(math.MaxInt64), Float(math.Inf(1))); got != -1 {
		t.Errorf("MaxInt64 vs +Inf = %d, want -1", got)
	}
	if got := CompareNumeric(Int(math.MinInt64), Float(math.Inf(-1))); got != 1 {
		t.Errorf("MinInt64 vs -Inf = %d, want 1", got)
	}
}

func TestHashConsistentWithEqual(t *testing.T) {
	pairs := [][2]Value{
		{Float(0), Float(math.Copysign(0, -1))},
		{Float(math.NaN()), Float(math.NaN())},
		{Int(5), Int(5)},
		{Str("x"), Str("x")},
		{Bytes([]byte{1, 2}), Bytes([]byte{1, 2})},
	}
	for _, p := range pairs {
		if !p[0].Equal(p[1]) {
			t.Fatalf("expected %v == %v", p[0], p[1])
		}
		if p[0].Hash() != p[1].Hash() {
			t.Errorf("equal values hash differently: %v %v", p[0], p[1])
		}
	}
}

func TestCoerce(t *testing.T) {
	cases := []struct {
		in   Value
		to   Type
		want Value
	}{
		{Int(7), TypeFloat, Float(7)},
		{Float(7.9), TypeInt, Int(7)},
		{Float(-7.9), TypeInt, Int(-7)},
		{Str("42"), TypeInt, Int(42)},
		{Str("4.5"), TypeFloat, Float(4.5)},
		{Int(1), TypeBool, Bool(true)},
		{Str("2024-01-02"), TypeDate, Date(19724)},
		{Str("2024-01-02 03:04:05"), TypeTimestamp, Timestamp(1704164645000000)},
		{Null(), TypeInt, Null()},
	}
	for _, c := range cases {
		got, err := Coerce(c.in, c.to)
		if err != nil {
			t.Errorf("Coerce(%v, %s): %v", c.in, c.to, err)
			continue
		}
		if !got.Equal(c.want) || got.T != c.want.T {
			t.Errorf("Coerce(%v, %s) = %v, want %v", c.in, c.to, got, c.want)
		}
	}
	if _, err := Coerce(Float(1e30), TypeInt); err == nil {
		t.Error("expected range error casting 1e30 to INTEGER")
	}
	if _, err := Coerce(Str("abc"), TypeInt); err == nil {
		t.Error("expected error casting 'abc' to INTEGER")
	}
}

func TestParseTypeName(t *testing.T) {
	for _, s := range []string{"int", "INTEGER", "bigint", "varchar(20)", "TEXT", "double precision", "boolean", "blob", "timestamp", "date"} {
		if _, err := ParseTypeName(s); err != nil {
			t.Errorf("ParseTypeName(%q): %v", s, err)
		}
	}
	for _, s := range []string{"numeric", "decimal(10,2)", "json", "uuid"} {
		if _, err := ParseTypeName(s); err == nil {
			t.Errorf("ParseTypeName(%q) should fail", s)
		}
	}
}
