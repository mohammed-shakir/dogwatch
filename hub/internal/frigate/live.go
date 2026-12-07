package frigate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Live opens the cameras' live streams from go2rtc, which runs inside
// Frigate. Its API needs no login, and only the hub reaches it, on the
// network the hub shares with Frigate.
type Live struct {
	base string
	http *http.Client
}

// ErrNoStream is go2rtc answering without a stream. Its answer is dropped:
// its error text can name a camera's source address.
var ErrNoStream = errors.New("go2rtc sent no stream")

func NewLive(base string) *Live {
	return &Live{base: strings.TrimSuffix(base, "/"), http: &http.Client{
		// No overall timeout: a stream lasts as long as someone watches.
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			// go2rtc answers once the camera is connected, which takes a dial
			// only when nothing else holds it.
			ResponseHeaderTimeout: 4 * time.Second,
			DisableCompression:    true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Stream opens a go2rtc stream as fragmented MP4: H.264 or H.265 video and
// AAC audio, without transcoding. It plays until ctx ends or the body is
// closed. The content type names the codecs, as a browser's Media Source
// Extensions need them.
func (l *Live) Stream(ctx context.Context, name string) (contentType string, body io.ReadCloser, err error) {
	if err := CheckStreamName(name); err != nil {
		return "", nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.base+"/api/stream.mp4?src="+url.QueryEscape(name), nil)
	if err != nil {
		return "", nil, err
	}
	// go2rtc sends a Safari browser to HLS instead.
	req.Header.Set("User-Agent", "dogwatch-hub")
	res, err := l.http.Do(req)
	if err != nil {
		return "", nil, err
	}
	contentType = res.Header.Get("Content-Type")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(contentType, "video/mp4") {
		res.Body.Close()
		return "", nil, fmt.Errorf("%w: %s", ErrNoStream, res.Status)
	}
	return contentType, res.Body, nil
}
