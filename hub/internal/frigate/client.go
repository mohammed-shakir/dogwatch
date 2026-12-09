package frigate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Client calls Frigate's internal API, which needs no login and is reachable
// only on the network the hub shares with Frigate and the broker.
type Client struct {
	base string
	http *http.Client
}

// apiWait bounds every call but a clip's.
const apiWait = 10 * time.Second

func NewClient(base string, c *http.Client) *Client {
	if c == nil {
		c = &http.Client{}
	}
	return &Client{base: strings.TrimSuffix(base, "/"), http: c}
}

// Config is the part of /api/config the hub checks.
type Config struct {
	Profiles map[string]struct {
		FriendlyName string `json:"friendly_name"`
	} `json:"profiles"`
	Cameras map[string]CameraConfig `json:"cameras"`
}

type CameraConfig struct {
	FFmpeg struct {
		Inputs []Input `json:"inputs"`
	} `json:"ffmpeg"`
	Audio struct {
		Enabled bool     `json:"enabled"`
		Listen  []string `json:"listen"`
	} `json:"audio"`
	// Snapshot images on MQTT.
	MQTT struct {
		Enabled bool `json:"enabled"`
	} `json:"mqtt"`
	Zones  map[string]json.RawMessage `json:"zones"`
	Record struct {
		Enabled    bool `json:"enabled"`
		Continuous struct {
			Days float64 `json:"days"`
		} `json:"continuous"`
	} `json:"record"`
	// Only the fields each profile sets.
	Profiles map[string]struct {
		Enabled *bool `json:"enabled"`
	} `json:"profiles"`
}

func (c *Client) Config(ctx context.Context) (*Config, error) {
	var cfg Config
	if err := c.get(ctx, "/api/config", &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Listens reports whether the camera has audio detection and an input for it.
func (c CameraConfig) Listens() bool {
	return c.Audio.Enabled && slices.ContainsFunc(c.FFmpeg.Inputs, func(in Input) bool { return slices.Contains(in.Roles, "audio") })
}

// RecordsContinuously reports whether the camera keeps every recording
// segment, not only those with motion or an event.
func (c CameraConfig) RecordsContinuously() bool {
	return c.Record.Enabled && c.Record.Continuous.Days > 0
}

// Input is one of a camera's ffmpeg inputs.
type Input struct {
	Roles []string `json:"roles"`
}

// RecordsWithDetect reports whether one input has both the detect and the
// record role. Frigate 0.18.3 then sends record online only for a separate
// record input, so the record status it reports means nothing.
func (c CameraConfig) RecordsWithDetect() bool {
	for _, in := range c.FFmpeg.Inputs {
		if slices.Contains(in.Roles, "detect") && slices.Contains(in.Roles, "record") {
			return true
		}
	}
	return false
}

func (c *Client) get(ctx context.Context, path string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, apiWait)
	defer cancel()
	res, err := c.open(ctx, path)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(v)
}

// open sends a GET and returns a 200 response, whose body the caller closes.
func (c *Client) open(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
		res.Body.Close()
		return nil, &StatusError{Path: path, Status: res.StatusCode}
	}
	return res, nil
}

// StatusError is an answer other than 200.
type StatusError struct {
	Path   string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("frigate %s: %d %s", e.Path, e.Status, http.StatusText(e.Status))
}

// ErrTooLarge is a picture or clip over the size the hub takes.
var ErrTooLarge = errors.New("frigate: larger than allowed")

// Latest returns the camera's latest frame as a JPEG, at most max bytes.
func (c *Client) Latest(ctx context.Context, camera string, max int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, apiWait)
	defer cancel()
	res, err := c.open(ctx, "/api/"+url.PathEscape(camera)+"/latest.jpg")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err == nil && int64(len(b)) > max {
		err = ErrTooLarge
	}
	return b, err
}

// RecordedUntil returns the end of the last recording segment that overlaps
// from to to; zero if none does.
func (c *Client) RecordedUntil(ctx context.Context, camera string, from, to time.Time) (time.Time, error) {
	var segs []struct {
		EndTime float64 `json:"end_time"`
	}
	q := url.Values{"after": {unix(from)}, "before": {unix(to)}}
	if err := c.get(ctx, "/api/"+url.PathEscape(camera)+"/recordings?"+q.Encode(), &segs); err != nil {
		return time.Time{}, err
	}
	var end float64
	for _, s := range segs {
		end = max(end, s.EndTime)
	}
	if end == 0 {
		return time.Time{}, nil
	}
	return time.UnixMilli(int64(end * 1000)), nil
}

// Clip writes the recording from start to end, whole seconds, as an MP4 to
// w: at most max bytes, read in one go. ctx bounds the whole download.
func (c *Client) Clip(ctx context.Context, camera string, start, end int64, w io.Writer, max int64) error {
	res, err := c.open(ctx, fmt.Sprintf("/api/%s/start/%d/end/%d/clip.mp4", url.PathEscape(camera), start, end))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	n, err := io.Copy(w, io.LimitReader(res.Body, max+1))
	if err == nil && n > max {
		err = ErrTooLarge
	}
	return err
}

func unix(t time.Time) string { return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', 3, 64) }

// ConnectedStreams names the go2rtc streams holding a connection to their
// source. An idle source is listed with its url alone; a connected one also
// has the connection's details.
func (c *Client) ConnectedStreams(ctx context.Context) ([]string, error) {
	var streams map[string]struct {
		Producers []map[string]json.RawMessage `json:"producers"`
	}
	if err := c.get(ctx, "/api/go2rtc/streams", &streams); err != nil {
		return nil, err
	}
	var out []string
	for name, s := range streams {
		for _, p := range s.Producers {
			delete(p, "url")
			if len(p) > 0 {
				out = append(out, name)
				break
			}
		}
	}
	sort.Strings(out)
	return out, nil
}
