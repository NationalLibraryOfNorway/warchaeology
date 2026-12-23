// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package flag

import (
	"testing"

	"github.com/spf13/viper"
)

func TestRepairFlags(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)

	var optional RepairFlags
	if optional.Standalone() || optional.Enabled() || len(optional.ToWarcRecordOptions()) != 0 {
		t.Fatal("zero-value flags enabled repair")
	}
	viper.Set(Repair, true)
	if optional.Standalone() || !optional.Enabled() || len(optional.ToWarcRecordOptions()) == 0 {
		t.Fatal("configured repair should enable record options without standalone mode")
	}
	viper.Set(Repair, false)
	standalone := NewRepairFlags(true)
	if !standalone.Standalone() || !standalone.Enabled() || len(standalone.ToWarcRecordOptions()) == 0 {
		t.Fatal("configuration disabled standalone repair")
	}
}
