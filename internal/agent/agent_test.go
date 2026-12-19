package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/uug-ai/babycam/internal/checkpoint"
	"github.com/uug-ai/babycam/internal/config"
	"github.com/uug-ai/babycam/internal/heartbeat"
	"github.com/uug-ai/babycam/internal/live"
	"github.com/uug-ai/babycam/internal/provider"
)

type fakeProvider struct {
	cams   []provider.Camera
	vitals []provider.Vitals
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Cameras(context.Context) ([]provider.Camera, error) {
	return f.cams, nil
}
func (f *fakeProvider) LiveStream(context.Context, provider.Camera) (live.Opener, error) {
	return nil, nil
}
func (f *fakeProvider) Vitals(context.Context) ([]provider.Vitals, error) { return f.vitals, nil }

func TestCamerasNaming(t *testing.T) {
	one := []provider.Camera{{ID: "OCD1", Name: "Nursery", Model: "Owlet Cam"}}
	cfg := config.Config{DeviceKey: "home", DeviceName: "Baby room"}
	if got := Cameras(one, cfg); got[0].Key != "home" || got[0].Name != "Baby room" {
		t.Fatalf("single camera %+v", got)
	}
	two := append(one, provider.Camera{ID: "OCD2", Name: "Guest Room"})
	cfg.Cameras = []config.Camera{{Match: "ocd2", Key: "-"}}
	got := Cameras(two, cfg)
	if got[0].Key != "home-nursery" || got[1].Key != "" {
		t.Fatalf("two cameras %+v", got)
	}
	cfg.Cameras = []config.Camera{{Match: "nursery", Key: "baby"}}
	if got := Cameras(two, cfg); got[0].Key != "baby" || got[0].Name != "baby" || got[1].Key != "home-guest-room" {
		t.Fatalf("mapped %+v", got)
	}
}

func TestVitalsSaved(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DeviceKey: "home", DataDir: dir, CameraRefresh: time.Hour, VitalsInterval: time.Minute}
	store, err := checkpoint.Open(filepath.Join(dir, "checkpoint.json"), "local", 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{}
	a := New(cfg, p, nil, store, &heartbeat.Sender{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.recordVitals([]provider.Vitals{{DeviceID: "AC2", HeartRate: 120, Oxygen: 98, Monitoring: true, Alerts: []string{"low_battery"}}, {DeviceID: "AC1"}})
	got := a.Vitals()
	if len(got) != 2 || got[0].DeviceID != "AC1" || got[1].HeartRate != 120 {
		t.Fatalf("%+v", got)
	}
	b, err := os.ReadFile(filepath.Join(dir, "vitals.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Wearables []provider.Vitals `json:"wearables"`
	}
	if err := json.Unmarshal(b, &saved); err != nil || len(saved.Wearables) != 2 {
		t.Fatalf("%s %v", b, err)
	}
}

func TestVitalsKeepMissingWearableUntilStale(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DeviceKey: "home", DataDir: dir, CameraRefresh: time.Hour, VitalsInterval: time.Minute}
	store, err := checkpoint.Open(filepath.Join(dir, "checkpoint.json"), "local", 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a := New(cfg, &fakeProvider{}, nil, store, &heartbeat.Sender{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := time.Now()
	a.now = func() time.Time { return now }
	a.recordVitals([]provider.Vitals{{DeviceID: "AC1"}, {DeviceID: "AC2"}})
	now = now.Add(time.Minute)
	a.recordVitals([]provider.Vitals{{DeviceID: "AC1"}}) // AC2's poll failed once
	if got := a.Vitals(); len(got) != 2 {
		t.Fatalf("missing wearable dropped at once: %+v", got)
	}
	now = now.Add(vitalsStale)
	a.recordVitals([]provider.Vitals{{DeviceID: "AC1"}})
	if got := a.Vitals(); len(got) != 1 || got[0].DeviceID != "AC1" {
		t.Fatalf("stale wearable kept: %+v", got)
	}
}
