//go:build linux && !android

package media

import "testing"

func TestEnvTruthy(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"1", "true", "TRUE", "yes", "on", " 1 "} {
		if !envTruthy(v) {
			t.Fatalf("envTruthy(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"", "0", "false", "no", "off"} {
		if envTruthy(v) {
			t.Fatalf("envTruthy(%q) = true, want false", v)
		}
	}
}

func TestLinuxHWCodecProbe(t *testing.T) {
	t.Logf("detected: PreferH264=%v HEVC=%v AV1=%v SABR_AV1=%v",
		PreferH264, SupportsHEVCHardware(), SupportsAV1Hardware(), SABRSupportsAV1())
	if PreferH264 != !SupportsHEVCHardware() {
		t.Fatalf("PreferH264=%v does not match !SupportsHEVCHardware()=%v", PreferH264, !SupportsHEVCHardware())
	}
}
