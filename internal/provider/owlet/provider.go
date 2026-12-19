package owlet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/uug-ai/babycam/internal/live"
	"github.com/uug-ai/babycam/internal/provider"
)

// DefaultPort is the port Owlet cameras listen on for TUTK LAN discovery
// (the Owlet app sets IOTC_Set_LanSearchPort(63616)); 32761 is TUTK's
// default.
const DefaultPort = 63616

// CameraConfig is a camera named in OWLET_CAMERAS.
type CameraConfig struct {
	DSN  string // the camera's serial (OCD...)
	Host string // its LAN IP; empty: found by broadcast or from Ayla
	Name string
}

// Provider serves an Owlet account's cameras and socks.
type Provider struct {
	Client *Client
	// Cameras are the configured cameras. Cameras Ayla lists are added.
	Configured []CameraConfig
	// Port is the cameras' TUTK discovery port (DefaultPort).
	Port int
	// FrameInfoSize forces the video frame info size (0 learns it).
	FrameInfoSize int
	// Verbose prints the TUTK exchange to stderr (debugging).
	Verbose bool
	Log     *slog.Logger

	mu    sync.Mutex
	hosts map[string]string // DSN -> LAN IP from Ayla
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "owlet" }

// NormalizeDSN uppercases a DSN and fixes the common 0/O typo of camera
// DSNs (they start with the letter O).
func NormalizeDSN(dsn string) string {
	dsn = strings.ToUpper(strings.TrimSpace(dsn))
	if strings.HasPrefix(dsn, "0CD") {
		dsn = "O" + dsn[1:]
	}
	return dsn
}

// isCamera tells an Owlet camera from a sock base station on Ayla.
func isCamera(d Device) bool {
	// Not the product name: that is the name the parent gave the device.
	model := strings.ToLower(d.Model + " " + d.OEMModel)
	return strings.HasPrefix(strings.ToUpper(d.DSN), "OCD") || strings.Contains(model, "cam")
}

// Cameras implements provider.Provider: the configured cameras, plus the
// cameras Ayla lists (not every camera shows up there).
func (p *Provider) Cameras(ctx context.Context) ([]provider.Camera, error) {
	seen := map[string]int{} // DSN: index in cams
	unnamed := map[string]bool{}
	var cams []provider.Camera
	for _, c := range p.Configured {
		dsn := NormalizeDSN(c.DSN)
		if _, ok := seen[dsn]; ok {
			continue
		}
		seen[dsn] = len(cams)
		name := c.Name
		if name == "" {
			name = "Owlet Cam " + lastN(dsn, 4)
			unnamed[dsn] = true
		}
		cams = append(cams, provider.Camera{ID: dsn, Name: name, Model: "Owlet Cam"})
	}
	devices, err := p.Client.Devices(ctx)
	if err != nil {
		if isStep(err, "token refresh") {
			// Signed out: the camera keys need the account too.
			return nil, err
		}
		if len(cams) > 0 {
			// The configured cameras still work: their keys come from
			// Owlet's key service, not from Ayla.
			p.logger().Warn("could not list the Owlet account's devices", "error", err)
			return cams, nil
		}
		return nil, err
	}
	hosts := map[string]string{}
	for _, d := range devices {
		if !isCamera(d) {
			continue
		}
		dsn := NormalizeDSN(d.DSN)
		if d.LANIP != "" {
			hosts[dsn] = d.LANIP
		}
		if i, ok := seen[dsn]; ok {
			// Configured only for its IP: take the name from the account.
			if unnamed[dsn] && d.ProductName != "" {
				cams[i].Name = d.ProductName
			}
			continue
		}
		seen[dsn] = len(cams)
		name := d.ProductName
		if name == "" {
			name = "Owlet Cam " + lastN(dsn, 4)
		}
		model := d.Model
		if model == "" {
			model = "Owlet Cam"
		}
		cams = append(cams, provider.Camera{ID: dsn, Name: name, Model: model})
	}
	p.mu.Lock()
	p.hosts = hosts
	p.mu.Unlock()
	return cams, nil
}

// host returns the camera's LAN IP: configured, from Ayla, or empty to find
// it by broadcast.
func (p *Provider) host(dsn string) string {
	for _, c := range p.Configured {
		if NormalizeDSN(c.DSN) == dsn && c.Host != "" {
			return c.Host
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hosts[dsn]
}

// LiveStream implements provider.Provider: the camera's video over the LAN.
func (p *Provider) LiveStream(ctx context.Context, cam provider.Camera) (live.Opener, error) {
	port := p.Port
	if port == 0 {
		port = DefaultPort
	}
	dsn := cam.ID
	return &Opener{
		Keys:          func(ctx context.Context) (CameraKeys, error) { return p.Client.CameraKeys(ctx, dsn) },
		Resolve:       func() string { return p.host(dsn) },
		Port:          port,
		FrameInfoSize: p.FrameInfoSize,
		Verbose:       p.Verbose,
	}, nil
}

// Vitals implements provider.VitalsProvider: every sock of the account.
func (p *Provider) Vitals(ctx context.Context) ([]provider.Vitals, error) {
	devices, err := p.Client.Devices(ctx)
	if err != nil {
		return nil, err
	}
	var out []provider.Vitals
	var errs []error
	for _, d := range devices {
		if isCamera(d) {
			continue
		}
		if err := p.Client.Activate(ctx, d.DSN); err != nil {
			errs = append(errs, fmt.Errorf("%s: activate: %w", d.DSN, err))
			continue
		}
		props, err := p.Client.Properties(ctx, d.DSN)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.DSN, err))
			continue
		}
		v, ok := ParseVitals(props)
		if !ok {
			continue // not a sock
		}
		v.DeviceID, v.Name = d.DSN, d.ProductName
		out = append(out, v)
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// alertProperties are the sock's alert properties and the alert names the
// agent reports.
var alertProperties = map[string]string{
	"LOW_OX_ALRT":      "low_oxygen",
	"CRIT_OX_ALRT":     "critical_oxygen",
	"HIGH_OX_ALRT":     "high_oxygen",
	"LOW_HR_ALRT":      "low_heart_rate",
	"HIGH_HR_ALRT":     "high_heart_rate",
	"LOW_BATT_ALRT":    "low_battery",
	"CRIT_BATT_ALRT":   "critical_battery",
	"LOST_POWER_ALRT":  "lost_power",
	"SOCK_DISCON_ALRT": "sock_disconnected",
}

// ParseVitals reads a sock's properties: the Sock 3 / Dream Sock send a
// REAL_TIME_VITALS JSON blob, the Sock 2 one property per reading. ok is
// false for a device without vitals.
func ParseVitals(props map[string]Property) (v provider.Vitals, ok bool) {
	v.Battery, v.Movement = -1, -1
	if rt, has := props["REAL_TIME_VITALS"]; has {
		var raw map[string]any
		if err := json.Unmarshal([]byte(rt.String()), &raw); err == nil {
			ok = true
			v.Oxygen = int(number(raw["ox"]))
			v.HeartRate = int(number(raw["hr"]))
			if b, has := raw["bat"]; has {
				v.Battery = int(number(b))
			}
			v.Charging = number(raw["chg"]) > 0
			v.SkinTemp = number(raw["st"])
			if m, has := raw["mv"]; has {
				v.Movement = int(number(m))
			}
			v.Time = parseTime(rt.DataUpdatedAt)
		}
	} else if _, has := props["CHARGE_STATUS"]; has {
		ok = true
		v.Oxygen = propInt(props, "OXYGEN_LEVEL")
		v.HeartRate = propInt(props, "HEART_RATE")
		if _, has := props["BATT_LEVEL"]; has {
			v.Battery = propInt(props, "BATT_LEVEL")
		}
		v.Charging = propInt(props, "CHARGE_STATUS") > 0
		if _, has := props["MOVEMENT"]; has {
			v.Movement = propInt(props, "MOVEMENT")
		}
		v.Time = parseTime(props["HEART_RATE"].DataUpdatedAt)
	}
	if !ok {
		return v, false
	}
	for name, alert := range alertProperties {
		if propInt(props, name) > 0 {
			v.Alerts = append(v.Alerts, alert)
		}
	}
	sort.Strings(v.Alerts)
	v.Monitoring = !v.Charging && propInt(props, "SOCK_OFF") == 0 && v.HeartRate > 0 && v.Oxygen > 0
	return v, true
}

func propInt(props map[string]Property, name string) int {
	p, ok := props[name]
	if !ok {
		return 0
	}
	n, err := strconv.ParseFloat(p.String(), 64)
	if err != nil {
		if b, err := strconv.ParseBool(p.String()); err == nil && b {
			return 1
		}
		return 0
	}
	return int(n)
}

func number(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	case bool:
		if n {
			return 1
		}
	}
	return 0
}

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func lastN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func (p *Provider) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.New(slog.DiscardHandler)
}
