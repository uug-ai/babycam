// Command babycam brings baby monitors (Owlet for now: BABYCAM_PROVIDER)
// into Kerberos Hub: it keeps their cameras online in Hub, serves Hub's live
// view and its record button, records clips of what the camera detects,
// uploads the recordings to Vault or Hub, and polls the wearable's vitals.
//
//	babycam run        serve the cameras (default)
//	babycam login      Owlet: sign in once and get a refresh token
//	babycam list       print the account's cameras and wearables
//	babycam vitals     print the wearables' vitals once
//	babycam live-test  open a camera's live stream and save some video
//	babycam version    print the version
package main

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/uug-ai/babycam/internal/agent"
	"github.com/uug-ai/babycam/internal/checkpoint"
	"github.com/uug-ai/babycam/internal/config"
	"github.com/uug-ai/babycam/internal/heartbeat"
	"github.com/uug-ai/babycam/internal/provider"
	"github.com/uug-ai/babycam/internal/upload"
)

var version = "dev"

func main() {
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "run":
		err = run(ctx)
	case "list":
		err = list(ctx)
	case "vitals":
		err = vitals(ctx)
	case "login":
		err = login(ctx, os.Args[2:])
	case "live-test":
		err = liveTest(ctx, os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "usage: babycam [run|login|list|vitals|live-test|version]\n")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "babycam:", err)
		os.Exit(1)
	}
}

type setup struct {
	cfg      config.Config
	log      *slog.Logger
	source   provider.Provider
	uploader upload.Uploader
	store    *checkpoint.Store
}

func load() (*setup, error) {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return nil, err
	}
	log := newLogger(cfg)

	source, err := newProvider(cfg, log)
	if err != nil {
		return nil, err
	}

	client := upload.NewHTTPClient(cfg.TLSInsecure)
	tusDir := filepath.Join(cfg.DataDir, "tus")
	var uploader upload.Uploader
	target := "local " + filepath.Join(cfg.DataDir, "recordings")
	switch cfg.Cloud {
	case config.CloudVault:
		uploader = &upload.Vault{
			URI: cfg.Vault.URI, AccessKey: cfg.Vault.AccessKey, SecretKey: cfg.Vault.SecretKey,
			Directory: cfg.Vault.Directory, Provider: cfg.Vault.Provider, CloudKey: cfg.Hub.PublicKey,
			Client: client, StateDir: tusDir,
		}
	case config.CloudHub:
		uploader = &upload.Hub{
			URI: cfg.Hub.URI, PublicKey: cfg.Hub.PublicKey, PrivateKey: cfg.Hub.PrivateKey,
			Region: cfg.Hub.Region, Client: client, StateDir: tusDir,
		}
	}
	if uploader != nil {
		target = uploader.Target()
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return nil, err
	}
	store, err := checkpoint.Open(filepath.Join(cfg.DataDir, "checkpoint.json"), target, 0, time.Now())
	if err != nil {
		return nil, err
	}
	return &setup{cfg: cfg, log: log, source: source, uploader: uploader, store: store}, nil
}

func run(ctx context.Context) error {
	s, err := load()
	if err != nil {
		return err
	}
	cfg := s.cfg
	sender := &heartbeat.Sender{
		HubURI: cfg.Hub.URI, HubKey: cfg.Hub.PublicKey, HubSite: cfg.Hub.Site,
		Version: "babycam-" + version, Started: time.Now(), Client: upload.NewHTTPClient(cfg.TLSInsecure),
	}
	if cfg.Cloud == config.CloudVault {
		sender.VaultURI, sender.VaultAccessKey, sender.VaultSecretKey = cfg.Vault.URI, cfg.Vault.AccessKey, cfg.Vault.SecretKey
		sender.VaultDirectory = cfg.Vault.Directory
	}
	target := "local disk"
	if s.uploader != nil {
		target = s.uploader.Target()
	}
	s.log.Info("babycam agent started", "version", version, "provider", s.source.Name(), "target", target,
		"events", strings.Join(cfg.Events, ","), "vitals_interval", cfg.VitalsInterval)
	ag := agent.New(cfg, s.source, s.uploader, s.store, sender, s.log)
	if missing := cfg.LiveViewMissing(); len(missing) == 0 {
		stop, err := startLiveView(ctx, cfg, ag, s.source, s.log)
		if err != nil {
			return err
		}
		defer stop()
	} else {
		s.log.Info("live view off", "missing", strings.Join(missing, ", "))
		if len(cfg.Events) > 0 {
			// Event clips use the live view's stream and recording.
			stop := startRecordingOnly(ctx, cfg, ag, s.source, s.log)
			defer stop()
		}
	}
	return ag.Run(ctx)
}

func list(ctx context.Context) error {
	s, err := load()
	if err != nil {
		return err
	}
	a := agent.New(s.cfg, s.source, s.uploader, s.store, &heartbeat.Sender{}, slog.New(slog.DiscardHandler))
	cams, err := a.LoadCameras(ctx)
	if err != nil {
		return err
	}
	if len(cams) == 0 {
		fmt.Printf("No cameras found in this %s account. Name them in OWLET_CAMERAS (the DSN is on the camera's label and in the Owlet app).\n", s.source.Name())
	}
	for _, cam := range cams {
		key := cam.Key
		if key == "" {
			key = "(skipped)"
		}
		fmt.Printf("camera %s  model=%q  device_key=%s\n  id=%s\n", cam.Label, cam.Model, key, cam.ID)
	}
	if vp, ok := s.source.(provider.VitalsProvider); ok {
		readings, err := vp.Vitals(ctx)
		if err != nil {
			fmt.Printf("wearables: %v\n", err)
			return nil
		}
		for _, v := range readings {
			fmt.Printf("wearable %s  id=%s  monitoring=%t  battery=%d%%\n", v.Name, v.DeviceID, v.Monitoring, v.Battery)
		}
	}
	return nil
}

func vitals(ctx context.Context) error {
	s, err := load()
	if err != nil {
		return err
	}
	vp, ok := s.source.(provider.VitalsProvider)
	if !ok {
		return fmt.Errorf("the %s provider has no wearables", s.source.Name())
	}
	readings, err := vp.Vitals(ctx)
	if err != nil {
		return err
	}
	if len(readings) == 0 {
		fmt.Println("No wearables (socks) in this account.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "WEARABLE\tMONITORING\tHEART RATE\tOXYGEN\tBATTERY\tCHARGING\tALERTS\tREAD AT")
	for _, v := range readings {
		at := "-"
		if !v.Time.IsZero() {
			at = v.Time.Local().Format("2006-01-02 15:04:05")
		}
		alerts := strings.Join(v.Alerts, ",")
		if alerts == "" {
			alerts = "-"
		}
		fmt.Fprintf(w, "%s (%s)\t%t\t%d bpm\t%d%%\t%d%%\t%t\t%s\t%s\n", v.Name, v.DeviceID, v.Monitoring, v.HeartRate, v.Oxygen, v.Battery, v.Charging, alerts, at)
	}
	return w.Flush()
}

// prompt reads a line from the terminal; secret input is not echoed.
func prompt(in *bufio.Reader, label string, secret bool) (string, error) {
	fmt.Fprint(os.Stderr, label)
	if secret && term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return string(b), err // a password may start or end with spaces
	}
	line, err := in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	if secret {
		return strings.TrimRight(line, "\r\n"), nil
	}
	return strings.TrimSpace(line), nil
}

func newLogger(cfg config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}
