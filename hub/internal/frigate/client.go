package frigate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Client calls Frigate's internal API, which needs no login and is reachable
// only on the stack's own network.
type Client struct {
	base string
	http *http.Client
}

func NewClient(base string, c *http.Client) *Client {
	if c == nil {
		c = &http.Client{Timeout: 10 * time.Second}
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
	Audio struct {
		Enabled bool     `json:"enabled"`
		Listen  []string `json:"listen"`
	} `json:"audio"`
	// Snapshot images on MQTT.
	MQTT struct {
		Enabled bool `json:"enabled"`
	} `json:"mqtt"`
	Zones map[string]json.RawMessage `json:"zones"`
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

func (c *Client) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
		return fmt.Errorf("frigate %s: %s", path, res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(v)
}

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
