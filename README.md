# babycam

Agent that brings baby monitors into Kerberos Hub, the way
[doorbell](https://github.com/uug-ai/doorbell) does for Nest and Ring and
[dashcam](https://github.com/uug-ai/dashcam) for dash cams. For each camera
of the account it:

- keeps the camera online in Hub (Kerberos Agent heartbeats),
- serves Hub's live view and its record button,
- records a clip when the camera detects motion or sound (optional),
- uploads the recordings to Kerberos Vault or Hub like agent recordings,
- reads the wearable's vitals (heart rate, oxygen, battery, alerts).

The first provider is **Owlet** (Owlet Cam, Cam 2, Dream Duo, Smart Sock /
Dream Sock).

> **Unofficial and not yet tested on a camera.** Owlet has no public API.
> The agent signs in like the Owlet app and talks to the camera the way the
> app does, as community projects do
> ([pyowletapi](https://github.com/ryanbdclark/pyowletapi), Home Assistant's
> Owlet integration, [Owlet-To-Rtsp](https://github.com/btoth525/Owlet-To-Rtsp)).
> Owlet can change or block this at any time. This first version is built
> from those projects' findings and has not been run against a real camera:
> start with `babycam live-test` (see [Bring-up](#bring-up)). It is not a
> medical device; never rely on it for the baby's safety.

## Baby monitor providers

The vendor is a plug-in, picked with `BABYCAM_PROVIDER`:

| Provider | `BABYCAM_PROVIDER` | Sign in | Live view | Event clips | Vitals |
|---|---|---|---|---|---|
| Owlet | `owlet` (default) | `babycam login` (refresh token) | yes, on the camera's LAN | motion, sound (camera flags) | Smart Sock / Dream Sock |

Everything else (Hub device keys, uploads, checkpoint, heartbeats, Hub live
view and its record button, event clips) is shared. A provider implements
`provider.Provider` in `internal/provider` (cameras, and `LiveStream`, which
opens a camera's stream as a `live.Opener`) and, for a wearable,
`provider.VitalsProvider`. Unlike Nest and Ring, baby cameras do not speak
WebRTC: a provider hands over the camera's H.264 frames (`live.FrameTrack`
turns them into RTP), and the relay passes them on to Hub viewers over
WebRTC. A detection the provider reports while the stream is open
(`live.Options.OnEvent`) records a clip.

## How it works (Owlet)

- **Account.** `babycam login` signs in with the Owlet email and password
  once (Firebase, as the Owlet app) and prints a refresh token. The agent
  turns it into short-lived tokens for Ayla Networks' cloud (the sock) and
  Owlet's camera key service. Firebase may hand out a new refresh token; the
  agent keeps the newest one in `data/owlet-token.json`.
- **Cameras.** The cameras named in `OWLET_CAMERAS` (by DSN), plus those the
  account lists on Ayla. With one camera it becomes the Hub device
  `AGENT_KEY`; with several, `AGENT_KEY-<camera name>`, unless
  `BABYCAM_CAMERAS` maps them.
- **Video.** For each stream the agent asks Owlet's key service
  (`camera-kms.owletdata.com`) for the camera's ThroughTek Kalay (TUTK)
  credentials (P2P id, auth key, AV password), connects to the camera on
  the LAN (UDP, discovery on port 63616), logs in to its DTLS-protected AV
  channel and starts the video (`IOTYPE_USER_IPCAM_START`). The TUTK client
  is pure Go, vendored from [go2rtc](https://github.com/AlexxIT/go2rtc)'s
  Wyze/Xiaomi support (`internal/tutk`), so no ThroughTek SDK or Android
  library is needed. Only direct LAN connections are made, not ThroughTek's
  relay servers: **the agent must run on the cameras' network**.
- **One viewer at a time.** An Owlet camera streams to one client. While the
  agent streams (a Hub viewer, a recording, or event watching), the Owlet
  app cannot show live video, and the other way round: a refused or busy
  camera is backed off from (1 minute, doubling to 10).
- **Live view.** As in doorbell: Hub's viewer publishes `request-hd-stream`
  on Hub's MQTT broker, the agent answers over WebRTC; one camera stream is
  shared by all viewers and stops 20 s after the last one leaves. Video
  only for now: the camera's audio is AAC, which WebRTC cannot carry.
- **Record button.** Hub's `record` (start, keep-alive, stop) records the
  stream to a fragmented MP4 (`<unix ms>-<device key>.mp4`), uploaded like
  an agent recording.
- **Event clips.** With `BABYCAM_EVENTS=motion,sound` the agent keeps each
  camera's stream open and records a clip while the camera flags motion or
  sound in its video frames, until `BABYCAM_EVENT_CLIP` after the last
  detection (at most `BABYCAM_MAX_CLIP`). A viewer pressing record takes
  the clip over. Off by default (see one viewer at a time).
- **Vitals.** Every `BABYCAM_VITALS_INTERVAL` the agent sets the sock's
  `APP_ACTIVE` (as the app does, or the sock stops sending live readings)
  and reads its properties: heart rate, oxygen, battery, charging,
  movement, skin temperature and the alerts Owlet raises. They are logged
  (alerts as warnings), kept in `data/vitals.json` and printed by
  `babycam vitals`. Sending them to Hub is a next step.

## Run

```sh
cp .env.example .env.local
go run ./cmd/babycam login >> .env.local   # asks for the region, email and password
# fill in AGENT_KEY, OWLET_CAMERAS and a target in .env.local
set -a; . ./.env.local; set +a
go run ./cmd/babycam list        # cameras and socks of the account
go run ./cmd/babycam vitals      # the sock's readings
go run ./cmd/babycam live-test   # 20 s of video from the camera to data/live/
go run ./cmd/babycam run         # serve the cameras
```

`login` uses the password once and stores nothing.

All settings are documented in [.env.example](.env.example); Hub and Vault
use the Kerberos Agent's `AGENT_*` names.

## Bring-up

The Owlet side is assembled from community findings and needs checking on a
real camera, in this order:

1. `babycam list` and `babycam vitals`: the sign-in, the device list and the
   sock's readings (the same API as pyowletapi).
2. `OWLET_DEBUG=true babycam live-test "<camera>"`: the camera keys, LAN
   discovery, DTLS handshake, AV login and video. Close the Owlet app on
   every phone first. The log says which frame info size it learned;
   `data/live/*.h264` should play in VLC or ffplay. Assumptions to confirm
   here: the AV password is the DTLS key source (as for Wyze), the start
   command is 0x1FF on channel 0, and the codec is H.264.
3. While `live-test` runs, make some noise and move in front of the camera:
   it logs every detection, to check the motion and sound flags before
   turning on `BABYCAM_EVENTS`.

## Docker

`ghcr.io/uug-ai/babycam` is a hardened image: a static binary on scratch,
running as 65532 with a read-only root. Its state is in `/data`, so mount a
volume there. It needs the cameras' LAN (UDP) and outbound HTTPS to Owlet
and to Vault or Hub:

```sh
docker run -d --name babycam --restart unless-stopped --read-only --network host \
  -v babycam-data:/data --env-file .env.local ghcr.io/uug-ai/babycam:<version>
```

With `OWLET_CAMERAS` giving each camera's IP, bridge networking works too;
broadcast discovery needs `--network host`.

## CI and releases

- **Check** (`.github/workflows/check.yml`, every push and pull request):
  `gofmt`, `go vet`, race tests, then the image for amd64 and arm64. The
  image build runs its own test stage (tests and `govulncheck`), then
  `image/smoke-test.sh` runs the hardened container offline: `version`
  works, unknown arguments exit 2, a missing configuration exits 1, and with
  Owlet out of reach the agent keeps running, writes its checkpoint to
  `/data`, and never logs the Owlet refresh token, the Vault secret or the
  Hub private key.
- **Bump release** (`.github/workflows/release-bump.yml`, run by hand):
  cuts the next version, then builds, hardens, signs and publishes
  `ghcr.io/uug-ai/babycam` for amd64 and arm64 through uug-ai/workflows
  (profile `standalone`).

## Owlet endpoints

| Request | Use |
|---|---|
| `POST www.googleapis.com/identitytoolkit/v3/relyingparty/verifyPassword` | `login`: email and password → refresh token |
| `POST securetoken.googleapis.com/v1/token` | refresh token → Firebase ID token |
| `GET ayla-sso[.eu].owletdata.com/mini/` | ID token → Ayla mini token |
| `POST user-field[-eu]-1a2039d9.aylanetworks.com/api/v1/token_sign_in` | mini token → Ayla access token |
| `GET ads-field[-eu]-1a2039d9.aylanetworks.com/apiv1/devices.json` | the account's devices |
| `POST .../dsns/<dsn>/properties/APP_ACTIVE/datapoints.json` | wake the sock's live readings |
| `GET .../dsns/<dsn>/properties.json` | the sock's vitals (`REAL_TIME_VITALS`, alerts) |
| `GET camera-kms.owletdata.com/kms/<dsn>` | the camera's TUTK P2P id, auth key and AV password |
| TUTK over UDP on the LAN (discovery port 63616) | the camera's video |

## License

MIT. `internal/tutk` is derived from go2rtc, MIT licensed, Copyright (c) 2022
Alexey Khit: see [internal/tutk/LICENSE.go2rtc](internal/tutk/LICENSE.go2rtc).
