// attest_cbor.go implements the tiny definite-length CBOR subset (RFC 8949)
// needed to parse WebAuthn-style attestation and assertion objects
// (Apple App Attest emits definite-length maps containing byte strings,
// text strings, arrays and unsigned integers). It deliberately supports
// ONLY that subset: no floats, tags, indefinite lengths or negative ints
// beyond decoding. Keeping it in-tree avoids a new external dependency.
package liveness

import (
	"errors"
	"fmt"
	"math"
	"sort"
)

// ErrCBORMalformed is returned for anything outside the supported subset.
var ErrCBORMalformed = errors.New("liveness: malformed or unsupported CBOR")

// cborDecode parses exactly one CBOR item from b and requires full
// consumption. Decoded values are uint64, []byte, string, []any,
// map[string]any, bool or nil.
func cborDecode(b []byte) (any, error) {
	v, off, err := cborDecodeItem(b, 0)
	if err != nil {
		return nil, err
	}
	if off != len(b) {
		return nil, fmt.Errorf("%w: trailing bytes", ErrCBORMalformed)
	}
	return v, nil
}

// cborDecodeItem decodes one item starting at off and returns the value
// plus the offset just past it.
func cborDecodeItem(b []byte, off int) (any, int, error) {
	if off >= len(b) {
		return nil, 0, ErrCBORMalformed
	}
	ib := b[off]
	off++
	major, info := ib>>5, ib&0x1f

	// readArg resolves the additional-information argument (inline, 1, 2,
	// 4 or 8 byte big-endian). Indefinite (31) and reserved (28-30) are
	// rejected.
	readArg := func() (uint64, error) {
		switch {
		case info < 24:
			return uint64(info), nil
		case info == 24:
			if off+1 > len(b) {
				return 0, ErrCBORMalformed
			}
			v := uint64(b[off])
			off++
			return v, nil
		case info == 25:
			if off+2 > len(b) {
				return 0, ErrCBORMalformed
			}
			v := uint64(b[off])<<8 | uint64(b[off+1])
			off += 2
			return v, nil
		case info == 26:
			if off+4 > len(b) {
				return 0, ErrCBORMalformed
			}
			v := uint64(b[off])<<24 | uint64(b[off+1])<<16 | uint64(b[off+2])<<8 | uint64(b[off+3])
			off += 4
			return v, nil
		case info == 27:
			if off+8 > len(b) {
				return 0, ErrCBORMalformed
			}
			var v uint64
			for i := 0; i < 8; i++ {
				v = v<<8 | uint64(b[off+i])
			}
			off += 8
			return v, nil
		}
		return 0, ErrCBORMalformed
	}

	switch major {
	case 0: // unsigned int
		v, err := readArg()
		return v, off, err
	case 1: // negative int — decoded but unused by App Attest payloads
		v, err := readArg()
		if err != nil {
			return nil, 0, err
		}
		if v > math.MaxInt64 {
			return nil, 0, ErrCBORMalformed
		}
		return -1 - int64(v), off, nil
	case 2, 3: // byte / text string
		n, err := readArg()
		if err != nil {
			return nil, 0, err
		}
		if n > uint64(len(b)-off) {
			return nil, 0, ErrCBORMalformed
		}
		raw := b[off : off+int(n)]
		off += int(n)
		if major == 2 {
			return append([]byte(nil), raw...), off, nil
		}
		return string(raw), off, nil
	case 4: // array
		n, err := readArg()
		if err != nil {
			return nil, 0, err
		}
		if n > uint64(len(b)-off) { // each element needs >= 1 byte
			return nil, 0, ErrCBORMalformed
		}
		out := make([]any, 0, n)
		for i := uint64(0); i < n; i++ {
			var v any
			v, off, err = cborDecodeItem(b, off)
			if err != nil {
				return nil, 0, err
			}
			out = append(out, v)
		}
		return out, off, nil
	case 5: // map
		n, err := readArg()
		if err != nil {
			return nil, 0, err
		}
		if n > uint64(len(b)-off) {
			return nil, 0, ErrCBORMalformed
		}
		out := make(map[string]any, n)
		for i := uint64(0); i < n; i++ {
			var k, v any
			k, off, err = cborDecodeItem(b, off)
			if err != nil {
				return nil, 0, err
			}
			ks, ok := k.(string)
			if !ok {
				return nil, 0, fmt.Errorf("%w: non-text map key", ErrCBORMalformed)
			}
			v, off, err = cborDecodeItem(b, off)
			if err != nil {
				return nil, 0, err
			}
			out[ks] = v
		}
		return out, off, nil
	case 7: // simple values: false/true/null only
		switch info {
		case 20:
			return false, off, nil
		case 21:
			return true, off, nil
		case 22, 23:
			return nil, off, nil
		}
		return nil, 0, fmt.Errorf("%w: unsupported simple value", ErrCBORMalformed)
	}
	return nil, 0, ErrCBORMalformed
}

// cborEncode serializes the supported value subset back to definite-length
// CBOR. Map keys are sorted for deterministic output (fixtures). Supported
// inputs: nil, bool, uint64, int (>= 0), []byte, string, []any,
// map[string]any.
func cborEncode(v any) ([]byte, error) {
	var out []byte
	err := cborAppend(&out, v)
	return out, err
}

func cborAppendHead(out *[]byte, major byte, arg uint64) {
	switch {
	case arg < 24:
		*out = append(*out, major<<5|byte(arg))
	case arg < 1<<8:
		*out = append(*out, major<<5|24, byte(arg))
	case arg < 1<<16:
		*out = append(*out, major<<5|25, byte(arg>>8), byte(arg))
	case arg < 1<<32:
		*out = append(*out, major<<5|26, byte(arg>>24), byte(arg>>16), byte(arg>>8), byte(arg))
	default:
		*out = append(*out, major<<5|27,
			byte(arg>>56), byte(arg>>48), byte(arg>>40), byte(arg>>32),
			byte(arg>>24), byte(arg>>16), byte(arg>>8), byte(arg))
	}
}

func cborAppend(out *[]byte, v any) error {
	switch t := v.(type) {
	case nil:
		*out = append(*out, 0xf6)
	case bool:
		if t {
			*out = append(*out, 0xf5)
		} else {
			*out = append(*out, 0xf4)
		}
	case uint64:
		cborAppendHead(out, 0, t)
	case int:
		if t < 0 {
			return fmt.Errorf("liveness: cbor: negative int unsupported: %d", t)
		}
		cborAppendHead(out, 0, uint64(t))
	case []byte:
		cborAppendHead(out, 2, uint64(len(t)))
		*out = append(*out, t...)
	case string:
		cborAppendHead(out, 3, uint64(len(t)))
		*out = append(*out, t...)
	case []any:
		cborAppendHead(out, 4, uint64(len(t)))
		for _, e := range t {
			if err := cborAppend(out, e); err != nil {
				return err
			}
		}
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		cborAppendHead(out, 5, uint64(len(keys)))
		for _, k := range keys {
			if err := cborAppend(out, k); err != nil {
				return err
			}
			if err := cborAppend(out, t[k]); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("liveness: cbor: unsupported type %T", v)
	}
	return nil
}

// cborMap asserts v is a decoded CBOR map.
func cborMap(v any) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, ErrCBORMalformed
	}
	return m, nil
}

// cborBytes asserts v is a decoded CBOR byte string.
func cborBytes(v any) ([]byte, error) {
	b, ok := v.([]byte)
	if !ok {
		return nil, ErrCBORMalformed
	}
	return b, nil
}
