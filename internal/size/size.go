// Package size reads a size such as 100T, 4MiB or 512.
package size

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Parse reads a size such as 100T, 4MiB or 512. A bare K, M, G or T is
// 1024-based, as Garage's own `bytesize` reads KiB, MiB and so on.
func Parse(s string) (int64, error) {
	text := strings.TrimSpace(s)
	if text == "" {
		return 0, errors.New("size: empty")
	}

	units := []struct {
		suffix string
		factor int64
	}{
		{"KiB", 1 << 10},
		{"MiB", 1 << 20},
		{"GiB", 1 << 30},
		{"TiB", 1 << 40},
		{"K", 1 << 10},
		{"M", 1 << 20},
		{"G", 1 << 30},
		{"T", 1 << 40},
	}

	factor := int64(1)
	for _, unit := range units {
		if strings.HasSuffix(text, unit.suffix) {
			factor = unit.factor
			text = strings.TrimSuffix(text, unit.suffix)
			break
		}
	}

	n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a size", s)
	}
	if n < 0 {
		return 0, fmt.Errorf("%q is negative", s)
	}
	if factor > 1 && n > math.MaxInt64/factor {
		return 0, fmt.Errorf("%q is larger than a size can be", s)
	}
	return n * factor, nil
}
