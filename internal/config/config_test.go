package config

import (
	"strings"
	"testing"
	"time"
)

func getenv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadDefaults(t *testing.T) {
	c, err := Load(getenv(map[string]string{
		"AGENT_KEY": "home", "OWLET_REFRESH_TOKEN": "rt",
		"BABYCAM_CAMERAS": "Nursery=nursery, OCD000123 = -",
		"OWLET_CAMERAS":   "OCD000123=192.168.1.40, OCD000456",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Provider != ProviderOwlet || c.Owlet.Region != "world" || c.Owlet.Port != 63616 || c.Owlet.FrameInfoSize != 0 {
		t.Fatalf("owlet defaults: %+v", c.Owlet)
	}
	if c.Cloud != CloudLocal || c.RemoveAfterUpload {
		t.Fatalf("local mode: %+v", c)
	}
	if c.HeartbeatInterval != 10*time.Second || c.CameraRefresh != time.Hour || c.VitalsInterval != time.Minute ||
		c.EventClip != 30*time.Second || c.MaxClip != 5*time.Minute || len(c.Events) != 0 {
		t.Fatalf("behaviour: %+v", c)
	}
	if len(c.Cameras) != 2 || c.Cameras[0] != (Camera{"Nursery", "nursery"}) || c.Cameras[1] != (Camera{"OCD000123", "-"}) {
		t.Fatalf("cameras %+v", c.Cameras)
	}
	if len(c.Owlet.Cameras) != 2 || c.Owlet.Cameras[0] != (OwletCamera{"OCD000123", "192.168.1.40"}) || c.Owlet.Cameras[1] != (OwletCamera{"OCD000456", ""}) {
		t.Fatalf("owlet cameras %+v", c.Owlet.Cameras)
	}
}

func TestLoadErrors(t *testing.T) {
	_, err := Load(getenv(map[string]string{
		"AGENT_CLOUD": "kstorage", "BABYCAM_CAMERAS": "nokey", "OWLET_REGION": "mars",
		"OWLET_CAMERAS": "OCD1=not-an-ip", "BABYCAM_EVENTS": "motion,crying", "BABYCAM_VITALS_INTERVAL": "2s", "OWLET_FRAME_INFO_SIZE": "2", "BABYCAM_EVENT_CLIP": "1s",
	}))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"AGENT_KEY", "OWLET_REFRESH_TOKEN", "OWLET_REGION", "OWLET_CAMERAS", "BABYCAM_CAMERAS",
		"BABYCAM_EVENTS", "BABYCAM_VITALS_INTERVAL", "AGENT_KERBEROSVAULT_URI", "OWLET_FRAME_INFO_SIZE", "BABYCAM_EVENT_CLIP"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestLoadBehaviour(t *testing.T) {
	c, err := Load(getenv(map[string]string{
		"AGENT_KEY": "home", "OWLET_REFRESH_TOKEN": "rt", "OWLET_REGION": "Europe",
		"BABYCAM_EVENTS": "Motion, sound", "BABYCAM_VITALS_INTERVAL": "0", "OWLET_FRAME_INFO_SIZE": "28",
		"AGENT_MQTT_URI": "wss://mq", "AGENT_HUB_KEY": "k",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Owlet.Region != "europe" || c.Owlet.FrameInfoSize != 28 || c.VitalsInterval != 0 {
		t.Fatalf("%+v", c)
	}
	if len(c.Events) != 2 || c.Events[0] != "motion" || c.Events[1] != "sound" {
		t.Fatalf("events %v", c.Events)
	}
	if missing := c.LiveViewMissing(); len(missing) != 0 {
		t.Fatalf("live view missing %v", missing)
	}
	_, err = Load(getenv(map[string]string{"AGENT_KEY": "home", "BABYCAM_PROVIDER": "nanit"}))
	if err == nil || !strings.Contains(err.Error(), "BABYCAM_PROVIDER") {
		t.Fatalf("unknown provider: %v", err)
	}
}
