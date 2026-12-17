// Copyright 2023 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package bytesize

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type Size int64

// Parse accepts a decimal byte count with an optional binary unit such as KB or GB.
func Parse(input string) (Size, error) {
	text := strings.TrimSpace(input)
	end := 0
	for end < len(text) && text[end] >= '0' && text[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, fmt.Errorf("invalid byte size %q", input)
	}
	var shift uint
	switch strings.ToUpper(strings.TrimSpace(text[end:])) {
	case "", "B":
	case "KB":
		shift = 10
	case "MB":
		shift = 20
	case "GB":
		shift = 30
	case "TB":
		shift = 40
	case "PB":
		shift = 50
	default:
		return 0, fmt.Errorf("invalid byte size %q", input)
	}
	count, err := strconv.ParseUint(text[:end], 10, 63)
	if err != nil || count > math.MaxInt64>>shift {
		return 0, fmt.Errorf("byte size %q exceeds int64 range", input)
	}
	return Size(count << shift), nil
}
