package media

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"
)

// DownloadSABR saves src's video with its audio muxed in to dst: the muxed
// fMP4 stream sabrPlan serves Windows, its init saying the duration. progress
// hears how far it has got of the whole. The file appears at dst only once
// complete.
func DownloadSABR(ctx context.Context, client *http.Client, headers map[string]string, src SABRSource, dst string, progress func(done, total time.Duration)) error {
	if src.Live {
		return errors.New("media: a live stream has no end to download to")
	}
	src.ForceMPEGTS, src.ForceMuxedFMP4 = false, true
	p, err := newSABRPlan(ctx, ctx, client, &src, headers)
	if err != nil {
		return err
	}
	n, cum := p.video.numSegs, p.video.cumDurSec
	total := time.Duration(cum[n] * float64(time.Second))
	init, err := p.muxedInit(total)
	if err != nil {
		return err
	}

	part := dst + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	defer os.Remove(part) // gone once renamed; left behind only by a failure
	defer f.Close()
	if _, err := f.Write(init); err != nil {
		return err
	}
	for i := range n {
		frag, err := p.muxedSegment(ctx, i)
		if err != nil {
			return err
		}
		if _, err := f.Write(frag); err != nil {
			return err
		}
		if progress != nil {
			progress(time.Duration(cum[i+1]*float64(time.Second)), total)
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(part, dst)
}
