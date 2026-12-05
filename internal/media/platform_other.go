//go:build android || (!darwin && !windows && !linux)

package media

// On Android no system player lives in this package: the TV app's ExoPlayer
// plays what the loopback proxy serves. Desktop Linux has its own, through
// GStreamer (gst_linux.go, #70); GOOS=android counts as linux too, so those
// files leave Android out.

// A live FLV's first playlist (flv_fmp4.go) starts at the newest keyframe of
// the CDN's GOP cache with 2.5 s after it: ExoPlayer buffers 2.5 s before it
// starts playing (DefaultLoadControl), which it would otherwise wait for.
const (
	fragStartBack = 2500 // ms
	fragStartHold = 0    // ms
)

// SupportsHEVCHardware reports true: every Android TV SoC since 2015 decodes
// HEVC in hardware.
func SupportsHEVCHardware() bool { return true }

// SupportsAV1Hardware reports false: few TV boxes decode AV1 in hardware,
// and a software AV1 decode stalls a 4K stream.
func SupportsAV1Hardware() bool { return false }
