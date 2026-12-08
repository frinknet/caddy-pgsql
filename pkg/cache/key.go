package cache

import (
	"fmt"
	"strconv"
)

var (
	tagString  = "string:"
	tagInt64   = "int64:"
	tagInt     = "int:"
	tagFloat64 = "float64:"
	tagBool    = "bool:"
	tagNil     = "nil:"
	tagBytes   = "[]uint8:"
)

const (
	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211
)

// Key hashes the generation, SQL text, and bind args into a cache key.
func Key(gen uint64, sqlText string, args []any) uint64 {
	var buf [256]byte
	b := strconv.AppendUint(buf[:0], gen, 10)
	b = append(b, 0)
	b = append(b, sqlText...)
	b = append(b, 0)

	for _, a := range args {
		switch v := a.(type) {
		case string:
			b = append(b, tagString...)
			b = append(b, v...)
		case int64:
			b = append(b, tagInt64...)
			b = strconv.AppendInt(b, v, 10)
		case int:
			b = append(b, tagInt...)
			b = strconv.AppendInt(b, int64(v), 10)
		case float64:
			b = append(b, tagFloat64...)
			b = strconv.AppendFloat(b, v, 'g', -1, 64)
		case bool:
			b = append(b, tagBool...)
			if v {
				b = append(b, "true"...)
			} else {
				b = append(b, "false"...)
			}
		case nil:
			b = append(b, tagNil...)
		case []byte:
			b = append(b, tagBytes...)
			b = append(b, v...)
		default:
			b = append(b, fmt.Sprintf("%T:%v", a, a)...)
			b = append(b, 0)
			continue
		}
		b = append(b, 0)
	}

	h := uint64(fnvOffset64)
	for _, c := range b {
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h
}