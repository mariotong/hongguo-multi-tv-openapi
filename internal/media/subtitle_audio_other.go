//go:build android || (!darwin && !windows && !linux)

package media

import (
	"context"
	"errors"
	"time"
)

func decodeSubtitlePCM(context.Context, string, time.Duration, func(time.Duration, []int16) bool) error {
	return errors.New("当前平台没有可用于 AI 字幕的系统音频解码器")
}
