package codec

import (
	"bytes"
	"math"
	"math/rand"
	"sort"
	"testing"

	"github.com/Jason-Muxin-Han/tessera/internal/types"
)

func TestValueRoundTrip(t *testing.T) {
	vals := []types.Value{
		types.Null(), types.Bool(true), types.Bool(false),
		types.Int(0), types.Int(-1), types.Int(math.MaxInt64), types.Int(math.MinInt64),
		types.Float(0), types.Float(-0.5), types.Float(math.Inf(1)), types.Float(math.NaN()),
		types.Timestamp(1704164645123456), types.Date(-1),
		types.Str(""), types.Str("héllo\x00wörld"), types.Bytes([]byte{0, 1, 2, 255}),
	}
	buf := EncodeTuple(nil, vals)
	got, err := DecodeTuple(buf)
	if err != nil {
		t.Fatalf("DecodeTuple: %v", err)
	}
	if len(got) != len(vals) {
		t.Fatalf("decoded %d values, want %d", len(got), len(vals))
	}
	for i := range vals {
		if got[i].T != vals[i].T || types.Compare(got[i], vals[i]) != 0 {
			t.Errorf("value %d: got %v (%s), want %v (%s)", i, got[i], got[i].T, vals[i], vals[i].T)
		}
	}
}

func TestDecodeTruncated(t *testing.T) {
	// Two fixed-width columns: cuts inside a column must fail, the cut exactly
	// at the column boundary decodes a valid prefix.
	buf := EncodeTuple(nil, []types.Value{types.Int(1), types.Float(2)})
	for cut := 1; cut < len(buf); cut++ {
		got, err := DecodeTuple(buf[:cut])
		if cut == 9 {
			if err != nil || len(got) != 1 {
				t.Errorf("cut at column boundary: got %d values, err=%v", len(got), err)
			}
			continue
		}
		if err == nil {
			t.Errorf("truncation to %d bytes decoded without error", cut)
		}
	}
	// A variable-length column whose length prefix is cut short.
	str := EncodeTuple(nil, []types.Value{types.Str("abcdef")})
	for cut := 1; cut < len(str); cut++ {
		if _, err := DecodeTuple(str[:cut]); err == nil {
			t.Errorf("string truncation to %d bytes decoded without error", cut)
		}
	}
}

func TestKeyOrderMatchesCompare(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	mk := func() types.Value {
		switch rng.Intn(6) {
		case 0:
			return types.Null()
		case 1:
			return types.Int(rng.Int63n(1000) - 500)
		case 2:
			return types.Float(rng.Float64()*1000 - 500)
		case 3:
			b := make([]byte, rng.Intn(5))
			for i := range b {
				b[i] = byte(rng.Intn(3))
			}
			return types.Str(string(b))
		case 4:
			return types.Bool(rng.Intn(2) == 0)
		default:
			return types.Timestamp(rng.Int63n(1000))
		}
	}
	vals := make([]types.Value, 500)
	for i := range vals {
		vals[i] = mk()
	}
	a := append([]types.Value(nil), vals...)
	b := append([]types.Value(nil), vals...)
	sort.SliceStable(a, func(i, j int) bool { return types.Compare(a[i], a[j]) < 0 })
	sort.SliceStable(b, func(i, j int) bool {
		return bytes.Compare(AppendKey(nil, b[i]), AppendKey(nil, b[j])) < 0
	})
	for i := range a {
		if types.Compare(a[i], b[i]) != 0 {
			t.Fatalf("mismatch at %d: %v vs %v", i, a[i], b[i])
		}
	}
}

func TestCompositeKeysAreUnambiguous(t *testing.T) {
	// ("ab", "c") and ("a", "bc") must not collide once concatenated.
	k1 := AppendKeyTuple(nil, []types.Value{types.Str("ab"), types.Str("c")})
	k2 := AppendKeyTuple(nil, []types.Value{types.Str("a"), types.Str("bc")})
	if bytes.Equal(k1, k2) {
		t.Fatal("composite keys collide")
	}
	if bytes.Compare(k1, k2) <= 0 {
		t.Fatal("expected (\"ab\",\"c\") > (\"a\",\"bc\")")
	}
}

func TestKeyEncodingCanonical(t *testing.T) {
	if !bytes.Equal(AppendKey(nil, types.Float(0)), AppendKey(nil, types.Float(math.Copysign(0, -1)))) {
		t.Error("+0 and -0 must encode identically")
	}
	nan1 := AppendKey(nil, types.Float(math.NaN()))
	nan2 := AppendKey(nil, types.Float(math.Copysign(math.NaN(), -1)))
	if !bytes.Equal(nan1, nan2) {
		t.Error("NaNs must encode identically")
	}
	if bytes.Compare(nan1, AppendKey(nil, types.Float(math.Inf(1)))) <= 0 {
		t.Error("NaN must sort above +Inf")
	}
}

func TestAppendRID(t *testing.T) {
	b := AppendRID(nil, 0x0102030405060708)
	want := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if !bytes.Equal(b, want) {
		t.Fatalf("AppendRID = %v, want %v", b, want)
	}
}
