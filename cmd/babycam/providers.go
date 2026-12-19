package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/uug-ai/babycam/internal/config"
	"github.com/uug-ai/babycam/internal/provider"
	"github.com/uug-ai/babycam/internal/provider/owlet"
	"github.com/uug-ai/babycam/internal/upload"
)

// newProvider builds the provider BABYCAM_PROVIDER names.
func newProvider(cfg config.Config, log *slog.Logger) (provider.Provider, error) {
	switch cfg.Provider {
	case config.ProviderOwlet:
		return newOwletProvider(cfg, log)
	default:
		return nil, fmt.Errorf("unsupported provider %q", cfg.Provider)
	}
}

// newOwletProvider starts from the newest saved refresh token: Firebase may
// replace it, and the agent saves each new one in its data directory.
func newOwletProvider(cfg config.Config, log *slog.Logger) (*owlet.Provider, error) {
	region, ok := owlet.Regions[cfg.Owlet.Region]
	if !ok {
		return nil, fmt.Errorf("OWLET_REGION: unsupported value %q", cfg.Owlet.Region)
	}
	file := owlet.TokenFile{Path: filepath.Join(cfg.DataDir, "owlet-token.json")}
	token, err := file.Load(cfg.Owlet.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("OWLET_REFRESH_TOKEN: %w", err)
	}
	httpClient := upload.NewHTTPClient(false)
	auth := owlet.NewAuth(region, token, httpClient)
	auth.OnRefreshToken = func(t string) {
		if err := file.Save(cfg.Owlet.RefreshToken, t); err != nil {
			log.Error("could not save the new Owlet refresh token: the agent may need babycam login after a restart", "path", file.Path, "error", err)
			return
		}
		log.Debug("saved the new Owlet refresh token", "path", file.Path)
	}
	cams := make([]owlet.CameraConfig, 0, len(cfg.Owlet.Cameras))
	for _, c := range cfg.Owlet.Cameras {
		cams = append(cams, owlet.CameraConfig{DSN: c.DSN, Host: c.Host})
	}
	return &owlet.Provider{
		Client:        &owlet.Client{Auth: auth, HTTP: httpClient},
		Configured:    cams,
		Port:          cfg.Owlet.Port,
		FrameInfoSize: cfg.Owlet.FrameInfoSize,
		Verbose:       cfg.Owlet.Debug,
		Log:           log,
	}, nil
}

// login signs in to the Owlet account once with its email and password and
// prints the OWLET_* lines for .env.local. The password is read without
// echo (or OWLET_PASSWORD), used once and not stored; only the .env lines go
// to stdout.
func login(ctx context.Context, args []string) error {
	if len(args) > 0 {
		fmt.Fprintf(os.Stderr, "usage: babycam login\n")
		os.Exit(2)
	}
	in := bufio.NewReader(os.Stdin)
	regionName := strings.ToLower(strings.TrimSpace(os.Getenv("OWLET_REGION")))
	var err error
	if regionName == "" {
		if regionName, err = prompt(in, "Owlet account region, world or europe [world]: ", false); err != nil {
			return err
		}
		if regionName = strings.ToLower(regionName); regionName == "" {
			regionName = "world"
		}
	}
	region, ok := owlet.Regions[regionName]
	if !ok {
		return fmt.Errorf("unknown region %q (world or europe)", regionName)
	}
	email := strings.TrimSpace(os.Getenv("OWLET_EMAIL"))
	if email == "" {
		if email, err = prompt(in, "Owlet account email: ", false); err != nil {
			return err
		}
	}
	password := os.Getenv("OWLET_PASSWORD")
	if password == "" {
		if password, err = prompt(in, "Owlet password: ", true); err != nil {
			return err
		}
	}
	if email == "" || password == "" {
		return errors.New("email and password are required")
	}
	token, err := owlet.Login(ctx, upload.NewHTTPClient(false), region, email, password)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Signed in. Put these in .env.local (the token gives access to the Owlet account: keep it secret).")
	fmt.Printf("OWLET_REGION=%s\nOWLET_REFRESH_TOKEN=%s\n", region.Name, token)
	return nil
}
