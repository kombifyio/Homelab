// Package safeconv converts between Go integer types without silent
// wrap-around. Every function saturates at the bounds of its target type, so
// a value that cannot be represented becomes the nearest representable one
// instead of a different, unrelated number. Use it where a size, count or
// duration crosses into a fixed-width type (protobuf fields, syscalls) and the
// nearest value is acceptable. Do not use it for a length prefix of a signed
// or canonical encoding: a saturated prefix makes the encoding ambiguous, so
// check the length and fail there instead. Use an explicit
// bit-reinterpretation with a justified gosec G115 suppression comment only where wrapping is
// the specified behavior (hashes).
package safeconv

import (
	"fmt"
	"math"
)

// IntToInt32 converts n to int32, saturating at the int32 range.
func IntToInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

// IntToUint32 converts n to uint32; negative values become 0 and values above
// math.MaxUint32 become math.MaxUint32.
func IntToUint32(n int) uint32 {
	if n < 0 {
		return 0
	}
	if uint64(n) > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(n)
}

// IntToUint64 converts n to uint64; negative values become 0.
func IntToUint64(n int) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// Int64ToInt32 converts n to int32, saturating at the int32 range.
func Int64ToInt32(n int64) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}

// Int64ToUint64 converts n to uint64; negative values become 0.
func Int64ToUint64(n int64) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// Uint64ToInt64 converts n to int64, saturating at math.MaxInt64.
func Uint64ToInt64(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

// Uint64ToInt converts n to int, saturating at math.MaxInt.
func Uint64ToInt(n uint64) int {
	if n > math.MaxInt {
		return math.MaxInt
	}
	return int(n)
}

// LenUint32 returns n, a length, as the uint32 length prefix of a signed,
// hashed or canonical encoding. Such a prefix must never saturate or wrap, or
// two different inputs could encode identically, so a length outside the
// uint32 range is a programming error and panics.
func LenUint32(n int) uint32 {
	if n < 0 || uint64(n) > math.MaxUint32 {
		panic(fmt.Sprintf("safeconv: length %d does not fit a uint32 length prefix", n))
	}
	return uint32(n)
}
