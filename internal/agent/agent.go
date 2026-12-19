// Package agent runs the babycam agent: it reads the cameras of a baby
// monitor account (a provider: Owlet), keeps them online in Hub with
// heartbeats, delivers the clips the live view and event detection record
// to Vault or Hub the way the Kerberos Agent uploads its own recordings,
// and polls the account's wearables (the sock) for vitals.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uug-ai/babycam/internal/checkpoint"
	"github.com/uug-ai/babycam/internal/config"
	"github.com/uug-ai/babycam/internal/heartbeat"
	"github.com/uug-ai/babycam/internal/provider"
	"github.com/uug-ai/babycam/internal/upload"
)

// Agent keeps the account's cameras in Hub and delivers their recordings.
type Agent struct {
	cfg        config.Config
	source     provider.Provider
	uploader   upload.Uploader // nil: keep recordings on disk only
	store      *checkpoint.Store
	heartbeats *heartbeat.Sender
	log        *slog.Logger
	now        func() time.Time

	cameras   atomic.Pointer[[]Camera]
	camerasAt time.Time
	online    atomic.Bool

	vitalsMu sync.Mutex
	vitals   map[string]provider.Vitals // by device ID
	seenAt   map[string]time.Time       // when each wearable was last read
}

// New builds an agent; uploader may be nil for local-only mode.
func New(cfg config.Config, source provider.Provider, uploader upload.Uploader, store *checkpoint.Store, heartbeats *heartbeat.Sender, log *slog.Logger) *Agent {
	return &Agent{cfg: cfg, source: source, uploader: uploader, store: store, heartbeats: heartbeats, log: log, now: time.Now,
		vitals: map[string]provider.Vitals{}, seenAt: map[string]time.Time{}}
}

// Cameras returns the cameras of the last successful camera list read.
func (a *Agent) Cameras() []Camera {
	if p := a.cameras.Load(); p != nil {
		return *p
	}
	return nil
}

// Run blocks until ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	a.prune()
	go a.heartbeatLoop(ctx)
	if vp, ok := a.source.(provider.VitalsProvider); ok && a.cfg.VitalsInterval > 0 {
		go a.vitalsLoop(ctx, vp)
	}
	for {
		if _, err := a.LoadCameras(ctx); err != nil && ctx.Err() == nil {
			a.setOnline(false, err)
			a.log.Warn("could not read the cameras, retrying in a minute", "error", err)
		} else if err == nil {
			a.setOnline(true, nil)
		}
		wait := time.Minute
		if a.online.Load() {
			wait = a.cfg.CameraRefresh
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// LoadCameras reads the camera list again when it is older than the refresh
// interval. A failed refresh keeps the previous list.
func (a *Agent) LoadCameras(ctx context.Context) ([]Camera, error) {
	if cams := a.cameras.Load(); cams != nil && a.now().Sub(a.camerasAt) < a.cfg.CameraRefresh {
		return *cams, nil
	}
	devices, err := a.source.Cameras(ctx)
	if err != nil {
		if cams := a.cameras.Load(); cams != nil {
			a.log.Warn("could not refresh the camera list, keeping the previous one", "error", err)
			return *cams, nil
		}
		return nil, fmt.Errorf("read the cameras of the %s account: %w", a.source.Name(), err)
	}
	cams := Cameras(devices, a.cfg)
	previous := a.cameras.Load()
	a.cameras.Store(&cams)
	a.camerasAt = a.now()
	if previous == nil || !slices.Equal(*previous, cams) {
		for _, c := range cams {
			if c.Key == "" {
				a.log.Info("camera skipped (BABYCAM_CAMERAS)", "camera", c.Label, "model", c.Model, "id", c.ID)
				continue
			}
			a.log.Info("camera", "camera", c.Label, "model", c.Model, "device_key", c.Key, "id", c.ID)
		}
		if len(cams) == 0 {
			a.log.Warn("the account has no cameras (name them in OWLET_CAMERAS if the account does not list them)", "provider", a.source.Name())
		}
	}
	return cams, nil
}

func (a *Agent) setOnline(online bool, reason error) {
	if a.online.Swap(online) == online {
		return
	}
	if online {
		a.log.Info("account reachable, sending heartbeats", "provider", a.source.Name())
	} else {
		a.log.Warn("account not reachable, heartbeats stopped", "provider", a.source.Name(), "reason", reason)
	}
}

func (a *Agent) devices() []heartbeat.Device {
	var out []heartbeat.Device
	for _, c := range a.Cameras() {
		if c.Key != "" {
			out = append(out, heartbeat.Device{Key: c.Key, Name: c.Name})
		}
	}
	return out
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	if !a.heartbeats.HubConfigured() && !a.heartbeats.VaultConfigured() {
		a.log.Info("heartbeats disabled: no Hub (AGENT_HUB_URI + AGENT_HUB_KEY) or Vault configured")
		return
	}
	ticker := time.NewTicker(a.cfg.HeartbeatInterval)
	defer ticker.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !a.online.Load() {
			continue
		}
		var errs []error
		for _, d := range a.devices() {
			if err := a.heartbeats.Send(ctx, d); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", d.Key, err))
			}
		}
		if err := errors.Join(errs...); err != nil {
			if !failing {
				a.log.Warn("heartbeat failed", "error", err)
			}
			failing = true
		} else if failing {
			a.log.Info("heartbeats delivered again")
			failing = false
		}
	}
}

// vitalsLoop reads the wearables every VitalsInterval, logs what changed
// (alerts at warning level) and keeps the latest readings in
// <data dir>/vitals.json.
func (a *Agent) vitalsLoop(ctx context.Context, vp provider.VitalsProvider) {
	failing := false
	for {
		readings, err := vp.Vitals(ctx)
		switch {
		case err != nil && ctx.Err() == nil:
			if !failing {
				a.log.Warn("could not read vitals", "error", err)
			}
			failing = true
		case err == nil:
			failing = false
			a.recordVitals(readings)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(a.cfg.VitalsInterval):
		}
	}
}

// Vitals returns the latest reading of every wearable.
func (a *Agent) Vitals() []provider.Vitals {
	a.vitalsMu.Lock()
	defer a.vitalsMu.Unlock()
	out := make([]provider.Vitals, 0, len(a.vitals))
	for _, v := range a.vitals {
		out = append(out, v)
	}
	slices.SortFunc(out, func(x, y provider.Vitals) int {
		if x.DeviceID < y.DeviceID {
			return -1
		}
		if x.DeviceID > y.DeviceID {
			return 1
		}
		return 0
	})
	return out
}

// vitalsStale is how long a wearable no poll returned stays listed.
const vitalsStale = time.Hour

func (a *Agent) recordVitals(readings []provider.Vitals) {
	a.vitalsMu.Lock()
	// A wearable missing from one poll keeps its reading (a poll can fail
	// for one sock only); one not read for vitalsStale is dropped.
	now := a.now()
	for id, at := range a.seenAt {
		if now.Sub(at) > vitalsStale {
			delete(a.vitals, id)
			delete(a.seenAt, id)
		}
	}
	for _, v := range readings {
		prev, seen := a.vitals[v.DeviceID]
		a.vitals[v.DeviceID] = v
		a.seenAt[v.DeviceID] = now
		log := a.log.With("device", v.DeviceID, "name", v.Name)
		if len(v.Alerts) > 0 && (!seen || !slices.Equal(prev.Alerts, v.Alerts)) {
			log.Warn("wearable alert", "alerts", v.Alerts, "heart_rate", v.HeartRate, "oxygen", v.Oxygen, "battery", v.Battery)
		}
		if !seen || prev.Monitoring != v.Monitoring {
			log.Info("wearable", "monitoring", v.Monitoring, "charging", v.Charging, "battery", v.Battery)
		}
		log.Debug("vitals", "heart_rate", v.HeartRate, "oxygen", v.Oxygen, "battery", v.Battery,
			"movement", v.Movement, "skin_temp", v.SkinTemp, "at", v.Time)
	}
	a.vitalsMu.Unlock()
	if err := a.saveVitals(); err != nil {
		a.log.Debug("could not save vitals", "error", err)
	}
}

func (a *Agent) saveVitals() error {
	b, err := json.MarshalIndent(map[string]any{"updated": a.now().UTC(), "wearables": a.Vitals()}, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(a.cfg.DataDir, "vitals.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// checkpointKeep is how long delivered recordings stay in the checkpoint.
const checkpointKeep = 30 * 24 * time.Hour

// prune forgets delivered recordings older than checkpointKeep, so the
// checkpoint does not grow forever.
func (a *Agent) prune() {
	cutoff := a.now().Add(-checkpointKeep).UnixMilli()
	removed, err := a.store.Prune(func(name string) bool {
		ms, _, ok := strings.Cut(name, "-")
		if !ok {
			return false
		}
		t, err := strconv.ParseInt(ms, 10, 64)
		return err == nil && t >= cutoff
	})
	if err != nil {
		a.log.Warn("could not save checkpoint", "error", err)
	} else if removed > 0 {
		a.log.Debug("forgot old recordings in the checkpoint", "count", removed)
	}
}

// stageError tells which step of delivering a recording failed.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

// DeliverRecording uploads a recording (the live view's record button or an
// event clip), or keeps it on disk without a target. It is named
// <unix ms>-<device key>.mp4, like the Kerberos Agent's recordings.
func (a *Agent) DeliverRecording(ctx context.Context, cam Camera, local string, start time.Time, duration time.Duration) error {
	name := filepath.Base(local)
	log := a.log.With("camera", cam.Label, "file", name)
	if a.uploader == nil {
		if err := a.store.MarkDone(name, time.Now()); err != nil {
			return &stageError{"checkpoint", err}
		}
		log.Info("kept on disk (no upload target)", "path", local, "duration", duration)
		return nil
	}
	started := time.Now()
	err := a.uploader.Upload(ctx, upload.Recording{
		Path:       local,
		FileName:   name,
		DeviceKey:  cam.Key,
		DeviceName: cam.Name,
		Timestamp:  start,
		Duration:   duration,
	})
	if err != nil {
		return &stageError{"upload", err}
	}
	if err := a.store.MarkDone(name, time.Now()); err != nil {
		return &stageError{"checkpoint", err}
	}
	log.Info("uploaded", "target", a.uploader.Target(), "took", time.Since(started).Round(time.Millisecond), "duration", duration)
	if a.cfg.RemoveAfterUpload {
		if err := os.Remove(local); err != nil {
			log.Warn("could not remove uploaded recording", "error", err)
		}
	}
	return nil
}
