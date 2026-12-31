package main

import "testing"

func TestBuildMemoryLimits(t *testing.T) {
	const gb = int64(1) << 30
	for _, tc := range []struct {
		configured string
		total      int64
		want       int64
	}{
		{"", 8 * gb, 6 * gb},
		{"", 2 * gb, 2 * gb},
		{"", 0, 2 * gb},
		{"5g", 8 * gb, 5 * gb},
		{"0", 8 * gb, 0},
		{"-1", 8 * gb, 0},
	} {
		got, err := buildMemoryLimits(tc.configured, tc.total)
		if err != nil || got.MemoryBytes != tc.want || got.MemorySwapBytes != -1 || got.PidsLimit != 512 {
			t.Errorf("%q on %d: got %+v, %v; want %d", tc.configured, tc.total, got, err, tc.want)
		}
	}
	if _, err := buildMemoryLimits("lots", 8*gb); err == nil {
		t.Error("an invalid limit must stop the build")
	}
}
