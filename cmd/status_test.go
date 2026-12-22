package cmd

import "testing"

func TestParseCPUPerc(t *testing.T) {
	cases := map[string]float64{
		"12.34%": 12.34,
		"0.00%":  0,
		" 5% ":   5,
		"bad":    0,
		"":       0,
	}
	for in, want := range cases {
		if got := parseCPUPerc(in); got != want {
			t.Errorf("parseCPUPerc(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestParseMemUsage(t *testing.T) {
	cases := map[string]int64{
		"100MiB / 1.9GiB": 100 << 20,
		"512B / 1GiB":     512,
		"2GiB / 4GiB":     2 << 30,
		"garbage":         0,
	}
	for in, want := range cases {
		if got := parseMemUsage(in); got != want {
			t.Errorf("parseMemUsage(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestHumanizeBytes(t *testing.T) {
	cases := map[int64]string{
		0:       "0B",
		512:     "512B",
		1 << 10: "1.0KiB",
		1 << 20: "1.0MiB",
		3 << 30: "3.0GiB",
	}
	for in, want := range cases {
		if got := humanizeBytes(in); got != want {
			t.Errorf("humanizeBytes(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestDeployedVersion(t *testing.T) {
	cases := map[string]string{
		"":                       "-",
		"main@abc1234":           "main@abc1234",
		"refs/tags/v1.2@abc1234": "tag:v1.2@abc1234",
		"native@0123456789abcdef0123456789abcdef": "native@0123456789ab",
	}
	for in, want := range cases {
		if got := deployedVersion(in); got != want {
			t.Errorf("deployedVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
