package agent

import (
	"regexp"
	"strings"

	"github.com/uug-ai/babycam/internal/config"
	"github.com/uug-ai/babycam/internal/provider"
)

// Camera is a camera of the provider and the Hub device it shows up as.
type Camera struct {
	ID    string // the provider's device ID
	Label string // name in the vendor's app
	Model string
	Key   string // Hub device key; empty: skipped
	Name  string // Hub device name
}

// Provider returns the provider's view of the camera.
func (c Camera) Provider() provider.Camera {
	return provider.Camera{ID: c.ID, Name: c.Label, Model: c.Model}
}

// skipKey in BABYCAM_CAMERAS leaves a camera out.
const skipKey = "-"

// Cameras names the Hub devices of the provider's cameras: BABYCAM_CAMERAS
// maps a camera by name or ID; otherwise the only camera is AGENT_KEY, and
// with several each is AGENT_KEY-<camera name>.
func Cameras(cams []provider.Camera, cfg config.Config) []Camera {
	out := make([]Camera, 0, len(cams))
	for _, d := range cams {
		c := Camera{ID: d.ID, Label: d.Name, Model: d.Model, Name: d.Name}
		if c.Name == "" {
			c.Name = d.Model
		}
		mapped := false
		for _, m := range cfg.Cameras {
			if strings.EqualFold(m.Match, d.ID) || strings.EqualFold(m.Match, d.Name) {
				c.Key, mapped = m.Key, true
				break
			}
		}
		switch {
		case mapped && c.Key == skipKey:
			c.Key = ""
		case mapped:
			// A key chosen in BABYCAM_CAMERAS is also the name Hub shows.
			c.Name = c.Key
		case len(cams) == 1:
			c.Key = cfg.DeviceKey
			if cfg.DeviceName != "" {
				c.Name = cfg.DeviceName
			}
		default:
			suffix := slug(d.Name)
			if suffix == "" {
				suffix = strings.ToLower(lastN(d.ID, 6))
			}
			c.Key = cfg.DeviceKey + "-" + suffix
		}
		out = append(out, c)
	}
	return out
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func lastN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
