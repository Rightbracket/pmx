package bridge

import "testing"

func TestNormalizeVersion(t *testing.T) {
	for in, want := range map[string]string{"03.27.02": "3.27.2", "3.0.10": "3.0.10", "00.01": "0.1", "": ""} {
		if got := normalizeVersion(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
}
