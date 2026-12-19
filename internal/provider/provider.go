// Package provider is the seam between the babycam agent and a baby
// monitor vendor. The agent serves Hub's live view, records clips and reads
// wearable vitals for any Provider; BABYCAM_PROVIDER picks which one runs
// (Owlet for now). A vendor plugs in by implementing Provider, plus
// VitalsProvider when it sells a wearable (a sock, a band) whose readings
// the agent can poll.
package provider

import (
	"context"
	"time"

	"github.com/uug-ai/babycam/internal/live"
)

// Camera is a camera of the vendor account.
type Camera struct {
	ID    string // the vendor's device id (Owlet: the DSN)
	Name  string // the name the vendor's app shows
	Model string
}

// Provider is a baby monitor vendor: its cameras and their live streams.
type Provider interface {
	// Name is the provider's short name, as in BABYCAM_PROVIDER.
	Name() string
	// Cameras lists the account's cameras the provider can serve.
	Cameras(ctx context.Context) ([]Camera, error)
	// LiveStream returns what opens the camera's stream. It fails when the
	// camera cannot stream.
	LiveStream(ctx context.Context, cam Camera) (live.Opener, error)
}

// Vitals is one reading of a wearable monitor.
type Vitals struct {
	DeviceID string // the vendor's id of the wearable (Owlet: the sock's DSN)
	Name     string
	Time     time.Time // when the wearable took the reading
	// Monitoring is true while the wearable is on the baby and reading.
	Monitoring bool
	HeartRate  int     // beats per minute; 0: unknown
	Oxygen     int     // SpO2 percent; 0: unknown
	Battery    int     // percent; -1: unknown
	Charging   bool    // on its charger
	SkinTemp   float64 // °C; 0: unknown
	Movement   int     // vendor scale; -1: unknown
	// Alerts are the alerts the vendor raises now (low_oxygen, ...).
	Alerts []string
}

// VitalsProvider is a Provider whose account has wearables.
type VitalsProvider interface {
	Provider
	// Vitals reads every wearable of the account once.
	Vitals(ctx context.Context) ([]Vitals, error)
}
