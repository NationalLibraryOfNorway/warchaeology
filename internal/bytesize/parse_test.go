// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package bytesize

import "testing"

func TestParse(t *testing.T) {
	for input, want := range map[string]Size{
		"123": 123, "25B": 25, "2kb": 2 << 10, " 12 mb ": 12 << 20,
		"1GB": 1 << 30, "1TB": 1 << 40, "1PB": 1 << 50,
		"0": 0, "1B": 1, "08": 8, "9223372036854775807": 9223372036854775807,
	} {
		if got, err := Parse(input); err != nil || got != want {
			t.Errorf("Parse(%q) = %d, want %d", input, got, want)
		}
	}
}

func TestInvalidSize(t *testing.T) {
	for _, input := range []string{"", "-1MB", "invalid", "2KiB", "8192PB", "9223372036854775808", "1.2GB", "1 2MB", "B"} {
		if _, err := Parse(input); err == nil {
			t.Errorf("Parse(%q) succeeded", input)
		}
	}
}
