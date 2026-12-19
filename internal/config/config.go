// Package config reads the babycam agent settings from the environment. Hub
// and Vault settings use the Kerberos Agent's AGENT_* names, so an agent
// configuration can be reused; BABYCAM_PROVIDER picks the baby monitor
// vendor, whose account is set with OWLET_* (Owlet), and the agent's
// behaviour is set with BABYCAM_*.
package config

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Baby monitor providers (BABYCAM_PROVIDER).
const ProviderOwlet = "owlet"

// Owlet is the Owlet account (an unofficial API, the one the Owlet app
// uses) and how to reach its cameras on the LAN.
type Owlet struct {
	Region string // world or europe
	// RefreshToken comes from babycam login. Firebase may replace it; the
	// agent keeps the newest one in its data directory.
	RefreshToken string
	// Cameras are cameras named by DSN, with their LAN IP when known
	// (OWLET_CAMERAS="OCD123=192.168.1.40,OCD456").
	Cameras []OwletCamera
	// Port is the cameras' TUTK LAN discovery port.
	Port int
	// FrameInfoSize forces the size of the camera's video frame info
	// (0 learns it from the stream).
	FrameInfoSize int
	// Debug prints the TUTK exchange to stderr.
	Debug bool
}

// OwletCamera is an entry of OWLET_CAMERAS.
type OwletCamera struct {
	DSN  string
	Host string
}

// Cloud targets.
const (
	CloudLocal = "local" // keep clips on disk, upload nothing
	CloudVault = "vault"
	CloudHub   = "hub"
)

type Hub struct {
	URI        string
	PublicKey  string
	PrivateKey string
	Region     string
	Site       string
}

type Vault struct {
	URI       string
	AccessKey string
	SecretKey string
	Directory string
	Provider  string
}

// MQTT is the Hub broker used for live view signaling, with the WebRTC
// relay settings (the Kerberos Agent's AGENT_MQTT_*, AGENT_STUN_URI,
// AGENT_TURN_*, AGENT_FORCE_TURN, AGENT_HUB_ENCRYPTION).
type MQTT struct {
	URI           string
	Username      string
	Password      string
	STUNURI       string
	TURNURI       string
	TURNUsername  string
	TURNPassword  string
	ForceTURN     bool
	HubEncryption bool
	// End-to-end encryption with the account's own keys (AGENT_ENCRYPTION*).
	Encryption             bool
	EncryptionPrivateKey   string
	EncryptionSymmetricKey string
}

// Camera maps a camera (by name or the provider's device ID) to a Hub device.
type Camera struct {
	Match string // camera name (case-insensitive) or device ID
	Key   string // Hub device key
}

type Config struct {
	// DeviceKey is the Hub device of the only camera, or the prefix of the
	// keys of cameras BABYCAM_CAMERAS does not map.
	DeviceKey  string
	DeviceName string
	Cameras    []Camera

	// Provider is the baby monitor vendor: ProviderOwlet (default).
	Provider string
	Owlet    Owlet

	HeartbeatInterval time.Duration
	// CameraRefresh is how often the camera list is read again.
	CameraRefresh time.Duration
	// VitalsInterval is how often the wearables' vitals are read; 0: never.
	VitalsInterval time.Duration

	// Events are the camera detections that record a clip (motion, sound);
	// empty: none. Watching for them keeps every camera's stream open.
	Events []string
	// EventClip is how long a clip goes on after the last detection.
	EventClip time.Duration
	// MaxClip caps the length of one clip.
	MaxClip time.Duration

	DataDir           string
	RemoveAfterUpload bool
	TLSInsecure       bool

	Cloud string // CloudLocal, CloudVault or CloudHub
	Hub   Hub
	Vault Vault
	MQTT  MQTT

	LogFormat string // text or json
	LogLevel  string
}

// Load reads the configuration through getenv (os.Getenv in production).
func Load(getenv func(string) string) (Config, error) {
	env := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}

	c := Config{
		DeviceKey:  env("AGENT_KEY", ""),
		DeviceName: env("AGENT_NAME", ""),
		Provider:   strings.ToLower(env("BABYCAM_PROVIDER", ProviderOwlet)),
		Owlet: Owlet{
			Region:       strings.ToLower(env("OWLET_REGION", "world")),
			RefreshToken: env("OWLET_REFRESH_TOKEN", ""),
			Debug:        env("OWLET_DEBUG", "false") == "true",
		},
		DataDir: env("BABYCAM_DATA_DIR", "data"),
		Hub: Hub{
			URI:        env("AGENT_HUB_URI", ""),
			PublicKey:  env("AGENT_HUB_KEY", ""),
			PrivateKey: env("AGENT_HUB_PRIVATE_KEY", ""),
			Region:     env("AGENT_HUB_REGION", ""),
			Site:       env("AGENT_HUB_SITE", ""),
		},
		Vault: Vault{
			URI:       env("AGENT_KERBEROSVAULT_URI", ""),
			AccessKey: env("AGENT_KERBEROSVAULT_ACCESS_KEY", ""),
			SecretKey: env("AGENT_KERBEROSVAULT_SECRET_KEY", ""),
			Directory: env("AGENT_KERBEROSVAULT_DIRECTORY", ""),
			Provider:  env("AGENT_KERBEROSVAULT_PROVIDER", ""),
		},
		MQTT: MQTT{
			URI:           env("AGENT_MQTT_URI", ""),
			Username:      env("AGENT_MQTT_USERNAME", ""),
			Password:      env("AGENT_MQTT_PASSWORD", ""),
			STUNURI:       env("AGENT_STUN_URI", ""),
			TURNURI:       env("AGENT_TURN_URI", ""),
			TURNUsername:  env("AGENT_TURN_USERNAME", ""),
			TURNPassword:  env("AGENT_TURN_PASSWORD", ""),
			ForceTURN:     env("AGENT_FORCE_TURN", "false") == "true",
			HubEncryption: env("AGENT_HUB_ENCRYPTION", "true") != "false",

			Encryption:             env("AGENT_ENCRYPTION", "false") == "true",
			EncryptionPrivateKey:   env("AGENT_ENCRYPTION_PRIVATE_KEY", ""),
			EncryptionSymmetricKey: env("AGENT_ENCRYPTION_SYMMETRIC_KEY", ""),
		},
		LogFormat: env("LOG_FORMAT", "text"),
		LogLevel:  env("LOG_LEVEL", "info"),
	}

	var errs []error
	if c.DeviceKey == "" {
		errs = append(errs, errors.New("AGENT_KEY is required"))
	}
	switch c.Provider {
	case ProviderOwlet:
		if c.Owlet.RefreshToken == "" {
			errs = append(errs, errors.New("OWLET_REFRESH_TOKEN is required (get one with: babycam login)"))
		}
		if c.Owlet.Region != "world" && c.Owlet.Region != "europe" {
			errs = append(errs, fmt.Errorf("OWLET_REGION: unsupported value %q (world or europe)", c.Owlet.Region))
		}
		for _, entry := range splitList(env("OWLET_CAMERAS", "")) {
			dsn, host, _ := strings.Cut(entry, "=")
			dsn, host = strings.TrimSpace(dsn), strings.TrimSpace(host)
			if dsn == "" || (host != "" && net.ParseIP(host) == nil) {
				errs = append(errs, fmt.Errorf("OWLET_CAMERAS: %q is not <camera DSN>[=<LAN IP>]", entry))
				continue
			}
			c.Owlet.Cameras = append(c.Owlet.Cameras, OwletCamera{DSN: dsn, Host: host})
		}
		ints := []struct {
			name string
			dst  *int
			fb   string
			max  int
		}{
			{"OWLET_PORT", &c.Owlet.Port, "63616", 65535},
			{"OWLET_FRAME_INFO_SIZE", &c.Owlet.FrameInfoSize, "0", 64},
		}
		for _, n := range ints {
			v, err := strconv.Atoi(env(n.name, n.fb))
			if err != nil || v < 0 || v > n.max || (n.name == "OWLET_FRAME_INFO_SIZE" && v > 0 && v < 16) {
				errs = append(errs, fmt.Errorf("%s: invalid value %q", n.name, env(n.name, n.fb)))
				continue
			}
			*n.dst = v
		}
	default:
		errs = append(errs, fmt.Errorf("BABYCAM_PROVIDER: unsupported value %q (owlet)", c.Provider))
	}

	for _, e := range splitList(strings.ToLower(env("BABYCAM_EVENTS", ""))) {
		switch e {
		case "motion", "sound", "alarm":
			c.Events = append(c.Events, e)
		case "none":
		default:
			errs = append(errs, fmt.Errorf("BABYCAM_EVENTS: unsupported event %q (motion, sound, alarm)", e))
		}
	}

	if c.MQTT.Encryption && (c.MQTT.EncryptionPrivateKey == "" || c.MQTT.EncryptionSymmetricKey == "") {
		errs = append(errs, errors.New("AGENT_ENCRYPTION=true needs AGENT_ENCRYPTION_PRIVATE_KEY and AGENT_ENCRYPTION_SYMMETRIC_KEY"))
	}

	for _, entry := range splitList(env("BABYCAM_CAMERAS", "")) {
		match, key, ok := strings.Cut(entry, "=")
		match, key = strings.TrimSpace(match), strings.TrimSpace(key)
		if !ok || match == "" || key == "" {
			errs = append(errs, fmt.Errorf("BABYCAM_CAMERAS: %q is not <camera name or id>=<hub device key>", entry))
			continue
		}
		c.Cameras = append(c.Cameras, Camera{Match: match, Key: key})
	}

	durations := []struct {
		name     string
		fallback string
		dst      *time.Duration
		positive bool
	}{
		{"BABYCAM_HEARTBEAT_INTERVAL", "10s", &c.HeartbeatInterval, true},
		{"BABYCAM_CAMERA_REFRESH", "1h", &c.CameraRefresh, true},
		{"BABYCAM_VITALS_INTERVAL", "1m", &c.VitalsInterval, false},
		{"BABYCAM_EVENT_CLIP", "30s", &c.EventClip, true},
		{"BABYCAM_MAX_CLIP", "5m", &c.MaxClip, true},
	}
	for _, d := range durations {
		v, err := parseDuration(env(d.name, d.fallback))
		if err != nil || (d.positive && v <= 0) {
			errs = append(errs, fmt.Errorf("%s: invalid duration %q", d.name, env(d.name, d.fallback)))
			continue
		}
		*d.dst = v
	}
	if c.EventClip > 0 && c.EventClip < 5*time.Second {
		// Ongoing detections are reported every second; shorter clips
		// could end between two reports.
		errs = append(errs, errors.New("BABYCAM_EVENT_CLIP: at least 5s"))
	}
	if c.VitalsInterval > 0 && c.VitalsInterval < 10*time.Second {
		errs = append(errs, errors.New("BABYCAM_VITALS_INTERVAL: at least 10s (or 0 to turn vitals off)"))
	}

	c.RemoveAfterUpload = env("AGENT_REMOVE_AFTER_UPLOAD", "true") != "false"
	c.TLSInsecure = env("AGENT_TLS_INSECURE", "false") == "true"

	switch strings.ToLower(env("AGENT_CLOUD", "")) {
	case "", "none", "local":
		c.Cloud = CloudLocal
	case "kstorage", "kerberosvault", "vault":
		c.Cloud = CloudVault
		for _, kv := range [][2]string{
			{"AGENT_KERBEROSVAULT_URI", c.Vault.URI},
			{"AGENT_KERBEROSVAULT_ACCESS_KEY", c.Vault.AccessKey},
			{"AGENT_KERBEROSVAULT_SECRET_KEY", c.Vault.SecretKey},
			{"AGENT_KERBEROSVAULT_DIRECTORY", c.Vault.Directory},
		} {
			if kv[1] == "" {
				errs = append(errs, fmt.Errorf("%s is required for AGENT_CLOUD=kstorage", kv[0]))
			}
		}
	case "kerberoshub", "s3", "hub":
		c.Cloud = CloudHub
		for _, kv := range [][2]string{
			{"AGENT_HUB_URI", c.Hub.URI},
			{"AGENT_HUB_KEY", c.Hub.PublicKey},
			{"AGENT_HUB_PRIVATE_KEY", c.Hub.PrivateKey},
			{"AGENT_HUB_REGION", c.Hub.Region},
		} {
			if kv[1] == "" {
				errs = append(errs, fmt.Errorf("%s is required for AGENT_CLOUD=kerberoshub", kv[0]))
			}
		}
	default:
		errs = append(errs, fmt.Errorf("AGENT_CLOUD: unsupported value %q (kstorage, kerberoshub or empty for local only)", getenv("AGENT_CLOUD")))
	}
	if c.Cloud == CloudLocal {
		// Clips are the only copy: never delete them.
		c.RemoveAfterUpload = false
	}

	return c, errors.Join(errs...)
}

// LiveViewMissing lists what live view still needs; empty when it can run.
func (c Config) LiveViewMissing() []string {
	var missing []string
	if c.MQTT.URI == "" {
		missing = append(missing, "AGENT_MQTT_URI")
	}
	if c.Hub.PublicKey == "" {
		missing = append(missing, "AGENT_HUB_KEY")
	}
	return missing
}

func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// parseDuration accepts Go durations plus a day suffix ("7d"); "0" is zero.
func parseDuration(v string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid duration %q", v)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q", v)
	}
	return d, nil
}
