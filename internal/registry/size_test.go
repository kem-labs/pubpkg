package registry

import "testing"

func TestFormatSize(t *testing.T) {
	for n, want := range map[int64]string{
		0:             "0 bytes",
		200:           "200 bytes",
		1023:          "1023 bytes",
		1024:          "1 KiB",
		20 << 10:      "20 KiB",
		1536:          "1.5 KiB",
		100 << 20:     "100 MiB",
		(1 << 20) + 1: "1 MiB",
		1 << 30:       "1 GiB",
		3 << 29:       "1.5 GiB",
		100_000_000:   "95.4 MiB",
	} {
		if got := formatSize(n); got != want {
			t.Errorf("formatSize(%d) = %q, want %q", n, got, want)
		}
	}
}
