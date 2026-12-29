<br/>
<p align="center">
    <a href="https://github.com/ad/domru/blob/master/LICENSE" target="_blank">
        <img src="https://img.shields.io/github/license/ad/domru" alt="GitHub license">
    </a>
    <a href="https://github.com/ad/domru/actions" target="_blank">
        <img src="https://img.shields.io/github/actions/workflow/status/ad/domru/go.yml?branch=master" alt="GitHub actions status">
    </a>
</p>

# ad/domru

Self-hosted web server and **Home Assistant App (Add-on)** for **Дом.ру («Умный Дом.ру»)** and **Электронный город («Мой Дом»)** intercoms and cameras (protocol `9.13.0` / `myhome.proptech.ru`), with multi-account support, real-time FCM doorbell notifications, SIP two-way audio, `go2rtc` / Frigate RTSP publishing, archive & clip playback, and 100% backward-compatible legacy v1 endpoints.

Inspired by [alexmorbo/domru](https://github.com/alexmorbo/domru) and [gentslava/domru-elektronny-gorod](https://github.com/gentslava/domru-elektronny-gorod).

## Contents

- [Features](#features)
- [Home Assistant App (Add-on) Setup](#home-assistant-app-add-on-setup)
- [Docker, Docker Compose & Native Binary](#docker-docker-compose--native-binary)
- [Configuration, Security (`DOMRU_API_KEY`) & Environment Variables](#configuration-security-domru_api_key--environment-variables)
- [`go2rtc` / Frigate / NVR RTSP Setup](#go2rtc--frigate--nvr-rtsp-setup)
- [Real-Time FCM Push, Events & SIP Two-Way Audio](#real-time-fcm-push-events--sip-two-way-audio)
- [`/v2/...` HTTP, SSE & WebSocket API Reference](#v2-http-sse--websocket-api-reference)
- [Legacy v1 API Reference (Backward Compatible)](#legacy-v1-api-reference-backward-compatible)
- [Home Assistant Automations & Lovelace Cards](#home-assistant-automations--lovelace-cards)
  - [Prerequisites (`configuration.yaml`)](#prerequisites-configurationyaml)
  - [1. Push Notification with Camera Snapshot & «Открыть дверь» Button](#1-push-notification-with-camera-snapshot--открыть-дверь-button)
  - [2. Yandex Station / «Алиса, открой дверь» + Chime Announcement](#2-yandex-station--алиса-открой-дверь--chime-announcement)
  - [3. Nighttime Do Not Disturb (DND) Schedule](#3-nighttime-do-not-disturb-dnd-schedule)
  - [4. Low-Balance & Days-to-Block Reminder](#4-low-balance--days-to-block-reminder)
  - [5. Wall-Panel Incoming Call, Cameras & Event/Clip History Lovelace Cards](#5-wall-panel-incoming-call-cameras--eventclip-history-lovelace-cards)
- [Requirements & License](#requirements--license)

---

## Features

- **Dual-brand & multi-account:** Supports both **Дом.ру** (`erth`, «Умный Дом.ру») and **Электронный город** (`ntk`, «Мой Дом») in the same instance, with any number of contracts/accounts.
- **Flexible login (`/login`):** 10- or 11-digit phone number or contract ID (auto-detects **password** vs **SMS**, auto-selects single contract on `HTTP 307`), plus direct **Access Token** login.
- **Multi-entrance door control & full camera discovery:** Intercom entrances (`entrances[]`), place cameras, courtyard/public/elevator cameras, neighbor entrance cameras, and mobile app visibility (`hidden`) flags.
- **Real-time doorbell calls (FCM push):** Pure-Go Google MTalk listener with graceful degradation and bounded circuit-breaker backoff (`15m → 1h → 6h → 24h`). Fans out simultaneously to Home Assistant (`domru_doorbell_call`), SSE (`/v2/events/stream`), WebSocket (`/v2/ws`), and an optional HMAC-signed Webhook.
- **Two-way voice calls (SIP):** Register-on-ring UDP SIP-UAS with browser WebSocket audio (`/v2/ws/call/downlink` + `/v2/ws/call/uplink`), optional `go2rtc` `eg_intercom_call` video+audio muxing, live incoming-call UI screen, and automatic call hangup when the door is opened via `/v2/door`.
- **Archive & clips:** Live and archive stream URLs, on-demand `ffmpeg` FLV→HLS archive remuxing, and a `Range`/`206`-capable MP4 clip proxy with automatic `423` prepare-polling and ISO-BMFF completeness checks.
- **Daily controls:** Do Not Disturb (DND) toggles, paginated event history, camera motion events, balance / days-to-block finances, emergency 5-digit temporal codes, home invite links, and temporary guest access passes.
- **100% legacy v1 compatibility:** Existing `/door`, `/snapshot`, `/stream`, `/cameras`, `/places`, `/events`, `/events/last`, `/finances`, `/operators`, and `/accounts*` routes remain untouched.

---

## Home Assistant App (Add-on) Setup

This repository is a Home Assistant **App (Add-on)** repository *(not a Marketplace / HACS custom integration)*.

1. In Home Assistant OS / Supervised, open **Settings → Apps → App Store** *(in older versions: **Settings → Add-ons → Add-on Store**)*.
2. Click **⋮** (top-right menu) → **Repositories**.
3. Add `https://github.com/ad/domru`, reload the store, and install **Domofon**.
4. Start the app and open **Open Web UI** (or the **Домофон** sidebar panel via Ingress).
5. Sign in with your phone/contract number (SMS or password) or existing access token.

> The add-on manifest ([`domofon/config.json`](domofon/config.json)) enables `"homeassistant_api": true` and `"ingress": true`:
> - Incoming doorbell events are automatically posted to Home Assistant Core as `domru_doorbell_call` events via `SUPERVISOR_TOKEN` (no extra webhook setup needed).
> - Accounts and global settings (`go2rtc`, notifications, optional `/v2` API key) are stored in `/share/domofon/account.json`.
> - Existing single-account v1 `/share/domofon/account.json` files are migrated automatically to the multi-account v2 format.

If you run **Home Assistant Container / Core** (without Supervisor), run `ghcr.io/ad/domru:latest` via Docker below and optionally point `DOMRU_WEBHOOK_URL` to a Home Assistant webhook automation.

---

## Docker, Docker Compose & Native Binary

### Docker (`ghcr.io/ad/domru`)

The container image is based on `alpine:latest` with `ca-certificates` and `ffmpeg` pre-installed (required for FLV→HLS archive remuxing and `go2rtc` call audio bridging).

```shell
docker pull ghcr.io/ad/domru:latest

cp example.accounts.json accounts.json
docker run -d --name domru \
  --restart unless-stopped \
  -p 8080:18000 \
  -e DOMRU_PORT=18000 \
  -v "$(pwd)/accounts.json:/share/domofon/account.json" \
  ghcr.io/ad/domru:latest
```

Then open `http://localhost:8080/login`:
1. Enter your phone number (`79xxxxxxxxx` or `9xxxxxxxxx`) or contract number — or switch to the **Токен** tab.
2. Select your contract/address (skipped automatically if you have only one contract) and enter the SMS code or password.
3. The account is saved to `/share/domofon/account.json` and you are redirected to the dashboard at `/`. Use **+ Добавить аккаунт** to add more contracts/accounts.

### Docker Compose

Edit [`docker-compose.yml`](docker-compose.yml) (optional environment variables are commented in the file) and start the stack:

```shell
cp example.accounts.json accounts.json
docker compose up -d
```

By default, Docker Compose maps host port `${DOMRU_HOST_PORT:-8080}` to container port `18000`.

### Build from Source (Go ≥ 1.27)

Dependencies are vendored so offline/hermetic builds work out of the box:

```shell
go build -mod=vendor -o domru .
./domru -config=accounts.json -port=18000
```

---

## Configuration, Security (`DOMRU_API_KEY`) & Environment Variables

All runtime settings can be edited live in the Web UI (**Настройки интеграции** on `/`) or via `PUT /v2/settings`, and are persisted in `account.json`. Environment variables and CLI flags override persisted values on startup (CLI flag > environment variable > `account.json`).

### API Key Protection for `/v2/...`

- By default, `/v2/...` endpoints allow unauthenticated LAN access.
- When `DOMRU_API_KEY` (or `settings.api_key` in `account.json`) is set, **every `/v2/...` HTTP, SSE, and WebSocket request** requires one of:
  - `Authorization: Bearer <key>`
  - `X-API-Key: <key>`
  - A valid `HttpOnly; SameSite=Strict` `domru_v2_session` cookie obtained via `POST /v2/auth/session` (used automatically by the LAN Web UI for `/v2/ws`, snapshots, and HLS; cleared via `DELETE /v2/auth/session`)
- Unauthorized requests receive `401 Unauthorized`.
- Requests proxied through **Home Assistant Ingress** (carrying `X-Ingress-Path` from the trusted HA Supervisor Ingress proxy IP `172.30.32.2`) bypass the `/v2/...` API key check so the built-in sidebar Web UI works seamlessly.
- Secrets (`access_token`, `refresh_token`, passwords, SMS codes, `go2rtc` password, `webhook_secret`, `api_key`, FCM/SIP secrets, emergency codes, home invites, and temporary pass links) are redacted in logs and masked in `GET /v2/settings`.

### Supported Environment Variables & CLI Flags

| Environment Variable | CLI Flag | Default | Description |
| --- | --- | --- | --- |
| `DOMRU_CONFIG` | `-config` | `/share/domofon/account.json` | Path to multi-account & settings JSON file |
| `DOMRU_PORT` | `-port` | `18000` | HTTP listen port |
| `DOMRU_API_KEY` | `-api-key` | *(empty)* | Optional API key required for `/v2/...` (outside HA Ingress) |
| `DOMRU_WEBHOOK_URL` | `-webhook-url` | *(empty)* | Optional HTTP(S) webhook URL receiving doorbell/call JSON events |
| `DOMRU_WEBHOOK_SECRET` | `-webhook-secret` | *(empty)* | Optional HMAC-SHA256 secret; adds `X-Domru-Signature: sha256=<hex>` |
| `DOMRU_GO2RTC_URL` | `-go2rtc-url` | *(empty)* | `go2rtc` HTTP API base URL (e.g. `http://127.0.0.1:1984`); setting enables `go2rtc` |
| `DOMRU_GO2RTC_RTSP_HOST` | `-go2rtc-rtsp-host` | *(host from URL)* | Override `go2rtc` RTSP `host[:port]` (default port `8554`) |
| `DOMRU_GO2RTC_USERNAME` | `-go2rtc-username` | *(empty)* | Optional `go2rtc` HTTP Basic Auth / RTSP username |
| `DOMRU_GO2RTC_PASSWORD` | `-go2rtc-password` | *(empty)* | Optional `go2rtc` HTTP Basic Auth / RTSP password |
| `DOMRU_GO2RTC_KEEP_WARM` | `-go2rtc-keep-warm` | `false` | Opt-in background `preload` for Frigate/NVR continuous RTSP |
| `DOMRU_FCM_ENABLED` | `-fcm-enabled` | `true` | Enable/disable real-time FCM push listener for accounts |
| `DOMRU_SIP_ENABLED` | `-sip-enabled` | `true` | Enable/disable register-on-ring SIP two-way audio for accounts |
| `SUPERVISOR_TOKEN` | — | *(injected by HA)* | Home Assistant Supervisor token for `domru_doorbell_call` Core Event API |
| `DOMRU_LOGIN` | `-login` | `0` | *(Legacy override)* Primary account login / phone |
| `DOMRU_OPERATOR` | `-operator` | `0` | *(Legacy override)* Primary account operator ID |
| `DOMRU_TOKEN` | `-token` | *(empty)* | *(Legacy override)* Primary account access token |
| `DOMRU_REFRESH` | `-refresh` | *(empty)* | *(Legacy override)* Primary account refresh token |
| `DOMRU_UUID` | `-uuid` | *(auto UUID)* | *(Legacy override)* Primary account device UUID |

---

## `go2rtc` / Frigate / NVR RTSP Setup

Configuring [go2rtc](https://github.com/AlexxIT/go2rtc) (standalone, HA add-on, or embedded via WebRTC Camera) is optional. Without it, snapshots, live redirect streams, archive HLS, MP4 clips, and browser WebSocket two-way audio all continue to work. With `go2rtc` enabled, you gain:

- **Audio on cameras** and lower-latency WebRTC / MSE playback.
- **Stable local RTSP URLs** (`rtsp://<go2rtc_host>:8554/eg_<camera_id>`) without editing `go2rtc.yaml` manually.
- **Combined intercom call stream (`eg_intercom_call`):** During an active SIP call, `ad/domru` automatically muxes the intercom video (`eg_<camera_id>`) with the visitor's live SIP audio (transcoded via `ffmpeg` `AudioBridge`) into `eg_intercom_call`, and cleans it up on hangup.

### How to Enable

1. Open the Web UI (`/`) → **Настройки интеграции** → **go2rtc** (or set `DOMRU_GO2RTC_URL` / call `PUT /v2/settings`).
2. Enter your `go2rtc` HTTP API URL (for example `http://192.168.1.10:1984` or `http://go2rtc:1984`), optional RTSP host/port, and optional Basic Auth credentials.
3. Click **Сохранить настройки**, then **Синхронизировать go2rtc** (or `POST /v2/go2rtc/sync`).

### Token Refresh & Frigate / NVR (`keep_warm`)

- Operator video URLs expire after ~30 minutes. `ad/domru` proactively refreshes every managed `eg_<camera_id>` source every **28m30s** (with `<60s` cold-start jitter and `15s..300s` failure backoff) without dropping connected viewers.
- Enable **Preload (`keep_warm`)** (and optionally `keep_warm_hidden`) if you feed streams into **Frigate** or another NVR: `ad/domru` attaches a `go2rtc` preload consumer and runs a **1-minute reconcile loop** to recover missing streams or idle producers. Leave `keep_warm` off if you only view cameras on demand.
- Inspect published RTSP URLs and producer/consumer counts (sanitized, without operator source URLs) via `GET /v2/go2rtc/status`.

Example **Frigate** camera configuration:

```yaml
cameras:
  intercom_entrance:
    ffmpeg:
      inputs:
        - path: rtsp://192.168.1.10:8554/eg_123456
          roles:
            - detect
            - record
```

---

## Real-Time FCM Push, Events & SIP Two-Way Audio

### FCM Push Listener & Circuit Breaker

- For every enabled account with `fcm_enabled=true`, `ad/domru` runs a pure-Go Google Android Checkin + FCM registration + TLS protobuf MCS listener (`mtalk.google.com:5228`) using the account's brand Firebase project (`ntk-myhome` for Электронный город, `myhome-3b9cc` for Дом.ру) and RFC 8291 Web Push decryption.
- **Graceful degradation:** FCM failures never prevent server startup or break REST/camera/door operations. After 3 consecutive socket failures, the listener aborts and hands off to a 2-minute watchdog with a bounded circuit breaker (`HEALTHY → SUSPECT → VERIFYING → OPEN`, backoff `15m → 1h → 6h → 24h`).
- Live per-account FCM status is shown in the Web UI and returned by `GET /v2/status`.

### Doorbell & Call Event Fan-Out

Every doorbell push (`ring`, `ended`) and SIP call-state transition (`ring`, `connecting`, `active`, `ended`, `error`) is broadcast simultaneously to:

1. **SSE:** `GET /v2/events/stream`
2. **WebSocket:** `GET /v2/ws`
3. **Home Assistant Core Event API:** `POST http://supervisor/core/api/events/domru_doorbell_call` (automatic when running as a Home Assistant App with `SUPERVISOR_TOKEN` and `ha_events_enabled: true`)
4. **Custom Webhook:** `POST` to `notifications.webhook_url` (optional `X-Domru-Signature: sha256=<hex>` HMAC-SHA256 header when `webhook_secret` is configured)

Event JSON payload:

```json
{
  "event_type": "ring",
  "account_id": "a1b2c3d4-...",
  "place_id": "12345",
  "access_control_id": "67890",
  "camera_id": "54321",
  "call_id": "call-uuid-...",
  "gate_name": "Подъезд 2",
  "apartment": "42",
  "allow_open": true,
  "go2rtc_stream": "eg_intercom_call",
  "reason": "",
  "timestamp": "2026-12-29T18:00:00Z"
}
```

### Register-on-Ring SIP Two-Way Audio

- On incoming FCM `ring`, `ad/domru` mints temporary SIP credentials (`POST .../sipdevices`), performs a UDP `REGISTER` with Digest MD5 auth + brand push params, receives the forked `INVITE`, replies `100 Trying`, and holds the call ready for up to 40s (no idle SIP registration is kept open between calls).
- **Answer (`POST /v2/calls/answer`):** Sends `200 OK` + SDP (G.711 PCMU `PT=0`, 8 kHz) and starts RTP + STUN keepalive (max call duration 120s).
- **Open door during a call (`POST /v2/door`):** Opens the door and automatically hangs up the ringing/active SIP call on that panel.
- **Hangup (`POST /v2/calls/hangup`):** Cleanly terminates an active or held call (`200 OK → ACK → BYE` when held, `BYE` when active).
- **Dual audio paths:**
  - **Built-in Web UI (works without `go2rtc`):** Visitor audio streams over `/v2/ws/call/downlink` (PCMU JSON batches decoded in Web Audio) and microphone audio streams over `/v2/ws/call/uplink?sample_rate=48000` (binary Int16 PCM resampled to 8 kHz G.711 µ-law).
  - **`go2rtc` AudioBridge:** When `go2rtc` is enabled, `ffmpeg` transcodes G.711 downlink to MPEG-TS/AAC and publishes `eg_intercom_call` (intercom video + visitor audio) for Home Assistant WebRTC cards.

> **Important — Browser HTTPS / Ingress requirement for microphone uplink:**
> Browsers restrict microphone capture (`navigator.mediaDevices.getUserMedia`) to **secure contexts**: **HTTPS** (e.g. Home Assistant via Nabu Casa or reverse proxy with TLS), **Home Assistant Ingress over HTTPS**, or `http://localhost`. Over plain LAN HTTP (`http://192.168.x.x:18000`), live video, visitor audio playback, answering, and door unlock still work, but the browser will block microphone uplink.

---

## `/v2/...` HTTP, SSE & WebSocket API Reference

All `/v2/...` data/action endpoints accept an optional `?accountID=<id>` query parameter (otherwise auto-resolved from cached `placeID`/`cameraID`/`accessControlID` ownership or the primary enabled account). List endpoints `/v2/places` and `/v2/cameras` also accept `?accountID=all` (or `?all=1`).

### Status & Settings

| Method | Endpoint | Parameters / Body | Description |
| --- | --- | --- | --- |
| `POST` / `DELETE` | `/v2/auth/session` | Header `X-API-Key` or `Authorization: Bearer` | Exchange API key for an `HttpOnly; SameSite=Strict` `domru_v2_session` cookie (or clear it with `DELETE`) |
| `GET` | `/v2/status` | — | App version, API-key flag, per-account brand & FCM status, `go2rtc` status, current SIP call state, notification subscriber count |
| `GET` | `/v2/settings` | — | Global `go2rtc`, `notifications`, and `api_key` settings (secrets masked) |
| `PUT` | `/v2/settings` | JSON `{api_key?, go2rtc?, notifications?}` | Update global runtime settings and apply live to active managers |

### Places, Finances, Access Controls, Cameras, Door, Snapshots & DND

| Method | Endpoint | Parameters / Body | Description |
| --- | --- | --- | --- |
| `GET` | `/v2/places` | `?placeID=`, `?accountID=<id\|all>` | Places via `/rest/v3/subscriber-places` |
| `GET` | `/v2/places/{placeID}/finances` | `?accountID=` | Balance, `amountSum`, `targetDate`, `daysToBlock`, `blocked`, `company` |
| `GET` | `/v2/places/{placeID}/accesscontrols` | `?accountID=` | Access controls including `entrances[]` and entrance-level `externalCameraId` |
| `GET` | `/v2/places/{placeID}/cameras` | `?accountID=` | Aggregated & deduplicated cameras (`intercom > place > public > neighbor`), `hidden` flag, and `go2rtc` `rtsp_url` |
| `GET` | `/v2/cameras` | `?accountID=<id\|all>` | Aggregated cameras across all places of one or all enabled accounts |
| `POST` / `GET` | `/v2/door` | Query or JSON: `placeID`/`place_id`, `accessControlID`/`access_control_id`, optional `entranceID`/`entrance_id`, `?accountID=` | Open door/entrance; automatically hangs up any ringing/active SIP call on that panel |
| `GET` | `/v2/cameras/{cameraID}/snapshot` | `?width=320&height=180&placeID=&placeholder=1&accountID=` | Camera JPEG snapshot (`placeholder=1` returns error JPEG instead of JSON error) |
| `GET` | `/v2/places/{placeID}/accesscontrols/{acID}/snapshot` | `?entranceID=&width=320&height=180&placeholder=1&accountID=` | Intercom/entrance JPEG snapshot |
| `GET` | `/v2/places/{placeID}/dnd` | `?accountID=` | Get Do Not Disturb items (`DO_NOT_DISTURB_ROOT`, `INTERCOM_CALLS`, `MANAGEMENT_COMPANY_CALLS`) |
| `POST` | `/v2/places/{placeID}/dnd` | JSON: `{"type":"...","status":bool}`, array `[{"type":...,"status":...}]`, `{"items":[...]}`, or map `{"DO_NOT_DISTURB_ROOT":true,"INTERCOM_CALLS":true}` | Atomically read-merge-write one or more DND flags |

### Events, Live/Archive Streams, HLS, MP4 Clips & `go2rtc`

| Method | Endpoint | Parameters / Body | Description |
| --- | --- | --- | --- |
| `GET` | `/v2/events` | `?placeID=<id1,id2>&page=0&accountID=` | Paginated event history (`occurredAt,DESC`) |
| `GET` | `/v2/cameras/{cameraID}/events` | `?lowerDate=&upperDate=&count=100&order=DESC&placeID=&accountID=` | Camera motion/archive events (defaults to last 24h) |
| `GET` | `/v2/cameras/{cameraID}/stream` | `?redirect=1&placeID=&accountID=` | Live stream URL JSON `{url, rtsp_url}` (or `302 Found` with `?redirect=1`) |
| `GET` | `/v2/cameras/{cameraID}/archive/stream` | `?ts=<unix>&tz=<offset_sec>&redirect=1&placeID=&accountID=` | Archive FLV stream URL at Unix timestamp `ts` |
| `POST` | `/v2/cameras/{cameraID}/archive/hls` | Query or JSON: `ts`, optional `tz`, `placeID` | Start on-demand `ffmpeg` FLV→HLS remux session; returns `{session_id, playlist_url}` |
| `GET` / `HEAD` | `/v2/cameras/{cameraID}/archive/hls/{sessionID}/{file}` | — | Serve HLS playlist (`index.m3u8`) and `.ts` segments |
| `DELETE` | `/v2/cameras/{cameraID}/archive/hls/{sessionID}` | — | Stop an active archive HLS session |
| `GET` / `HEAD` | `/v2/events/{eventID}/download` | `?placeID=&accountID=` | MP4 clip proxy with `423` prepare-polling, `moov` check, bounded cache, and `Accept-Ranges` / `206` seeking |
| `GET` | `/v2/go2rtc/status` | — | Sanitized `go2rtc` stream health, producer/consumer counts, and RTSP URLs |
| `POST` | `/v2/go2rtc/sync` | — | Trigger immediate camera discovery & `go2rtc` stream/preload synchronization |

### Emergency Codes, Home Invites & Temporary Guest Passes

| Method | Endpoint | Parameters / Body | Description |
| --- | --- | --- | --- |
| `GET` | `/v2/accesscontrols/{acID}/temporal-code` | `?placeID=&accountID=` | On-demand emergency 5-digit keypad code (`404` if unavailable; never logged) |
| `POST` | `/v2/places/{placeID}/invite` | `?accountID=` | Create 30-min home membership invite `{link, message}` (one-shot; never logged/persisted) |
| `GET` | `/v2/places/{placeID}/temp-passes/meta` | `?accountID=` | Allowed TTLs (`ttls`) and eligible doors (`access_controls`) |
| `GET` | `/v2/places/{placeID}/temp-passes` | `?accountID=` | Active temporary passes (`sharedLinkMessage` redacted out of list responses) |
| `POST` | `/v2/places/{placeID}/temp-passes` | JSON `{"ttl": 3600, "access_control_ids": [123]}` | Create temporary guest pass (returns `sharedLinkMessage` once; `404` if service not enabled) |
| `DELETE` | `/v2/places/{placeID}/temp-passes/{passID}` | `?accountID=` | Revoke temporary pass and verify removal |

### SIP Call Control, Realtime Events & Audio Streams

| Method | Endpoint | Parameters / Body | Description |
| --- | --- | --- | --- |
| `GET` | `/v2/calls/state` | — | Current SIP call snapshot (`phase`: `idle`/`ringing`/`connecting`/`active`/`ended`/`error`, `call_id`, `place_id`, `access_control_id`, `camera_id`, `gate_name`, `go2rtc_stream`) |
| `POST` | `/v2/calls/answer` | — | Answer the currently ringing call |
| `POST` | `/v2/calls/{callID}/answer` | — | Answer a specific ringing call by `callID` |
| `POST` | `/v2/calls/hangup` | — | Hang up / reject the current call |
| `POST` | `/v2/calls/{callID}/hangup` | — | Hang up / reject a specific call by `callID` |
| `GET` | `/v2/events/stream` | — | Server-Sent Events (SSE) realtime doorbell & call-state stream |
| `GET` | `/v2/ws` | — | WebSocket JSON realtime doorbell & call-state stream |
| `GET` | `/v2/ws/call/downlink` | — | WebSocket visitor audio stream (`{codec:"PCMU", sample_rate:8000, frame_ms:20, data:"<b64>"}`, `{ended:true}` on hangup) |
| `GET` | `/v2/ws/call/uplink` | `?sample_rate=48000` (or `?rate=`, `8000..192000`) | WebSocket binary Int16 little-endian mono PCM microphone uplink → SIP G.711 PCMU |

---

## Legacy v1 API Reference (Backward Compatible)

All existing v1 routes and multi-account UI/management endpoints remain preserved without breaking changes:

| Endpoint | Method | Description |
| --- | --- | --- |
| `/` | `GET` | Multi-account dashboard, live incoming-call screen, settings, and HA YAML generator |
| `/login` | `GET`/`POST` | Unified auth page (phone/contract auto-detecting password vs SMS, plus Access Token tab) |
| `/login/password` | `POST` | Complete password login |
| `/login/token` | `POST` | Complete direct Access Token login |
| `/login/address` | `GET`/`POST` | Select contract/address and request SMS code |
| `/sms` | `POST` | Confirm SMS code and save account |
| `/accounts` | `GET`/`POST` | List configured accounts (JSON, without tokens) / add account |
| `/accounts/{id}` | `GET`/`PUT`/`DELETE` | Get, update, or delete an account |
| `/accounts/{id}/enable` | `POST` | Enable an account |
| `/accounts/{id}/disable` | `POST` | Disable an account |
| `/accounts/{id}/primary` | `POST` | Set an enabled account as primary |
| `/cameras` | `GET` | Legacy camera list (`?accountID=<id>` or `?accountID=all`) |
| `/door` | `GET`/`POST` | Open door by `placeID` and `accessControlID` (optional `accountID`) |
| `/events` | `GET` | Legacy events list by `placeID` (optional `accountID`) |
| `/events/last` | `GET` | Last event by `placeID` (optional `accountID`) |
| `/finances` | `GET` | Legacy finances (`?accountID=<id>` or `?accountID=all`) |
| `/operators` | `GET` | Operators list |
| `/places` | `GET` | Legacy places list (`?accountID=<id>` or `?accountID=all`) |
| `/snapshot` | `GET` | Legacy JPEG snapshot by `placeID` and `accessControlID` |
| `/stream` | `GET` | Legacy stream URL by `cameraID`, optional `placeID` and `accountID` |

---

## Home Assistant Automations & Lovelace Cards

The recipes below are adapted from [`gentslava.github.io/domru-elektronny-gorod`](https://gentslava.github.io/domru-elektronny-gorod/) to work directly with **ad/domru v2** (`/v2/...`, the `domru_doorbell_call` Home Assistant event, and `go2rtc` `eg_<camera_id>` / `eg_intercom_call` streams).

Replace the placeholders with your actual values (all IDs are shown on the **Домофон** Web UI dashboard):
- `DOMRU_HOST:18000` — IP/hostname of Home Assistant (or Docker host) running `ad/domru`
- `YOUR_PLACE_ID`, `YOUR_AC_ID`, `YOUR_CAMERA_ID` — your place, access control, and camera IDs
- `notify.mobile_app_YOUR_PHONE` — your Home Assistant Companion app notify service
- If you configured `DOMRU_API_KEY`, add `headers: { X-API-Key: !secret domru_api_key }` to every `rest_command` and `rest` sensor below.

### Prerequisites (`configuration.yaml`)

```yaml
rest_command:
  # Open any door/entrance dynamically (accepts place_id, access_control_id, optional entrance_id)
  domru_open_door:
    url: >-
      http://DOMRU_HOST:18000/v2/door?placeID={{ place_id }}&accessControlID={{ access_control_id }}
      {%- if entrance_id is defined and entrance_id %}&entranceID={{ entrance_id }}{% endif %}
    method: POST
    # Uncomment if DOMRU_API_KEY is configured:
    # headers:
    #   X-API-Key: !secret domru_api_key

  # Toggle Do Not Disturb items atomically for a place
  domru_set_dnd:
    url: "http://DOMRU_HOST:18000/v2/places/{{ place_id }}/dnd"
    method: POST
    content_type: "application/json"
    payload: >-
      {"DO_NOT_DISTURB_ROOT": {{ root | tojson }}, "INTERCOM_CALLS": {{ intercom | tojson }}}

  # SIP call controls
  domru_call_answer:
    url: "http://DOMRU_HOST:18000/v2/calls/answer"
    method: POST
  domru_call_hangup:
    url: "http://DOMRU_HOST:18000/v2/calls/hangup"
    method: POST

# Generic camera (or add via Settings → Devices & Services → Generic Camera)
# If go2rtc is enabled, use stream_source: rtsp://GO2RTC_HOST:8554/eg_YOUR_CAMERA_ID
camera:
  - platform: generic
    name: "Домофон подъезд"
    still_image_url: "http://DOMRU_HOST:18000/v2/cameras/YOUR_CAMERA_ID/snapshot?width=640&height=360&placeholder=1"
    stream_source: "rtsp://GO2RTC_HOST:8554/eg_YOUR_CAMERA_ID"
```

---

### 1. Push Notification with Camera Snapshot & «Открыть дверь» Button

When someone rings any of your intercoms, Home Assistant receives the real-time `domru_doorbell_call` (`event_type: ring`) event and sends a push notification with a live camera snapshot and an **«Открыть дверь»** action button. Tapping the button opens the exact door that rang (and automatically hangs up the ringing SIP call).

```yaml
automation:
  - alias: "Домофон: пуш с кадром и кнопкой «Открыть дверь»"
    mode: parallel
    triggers:
      - trigger: event
        event_type: domru_doorbell_call
        event_data:
          event_type: ring
    actions:
      - variables:
          place_id: "{{ trigger.event.data.place_id }}"
          ac_id: "{{ trigger.event.data.access_control_id }}"
          gate: "{{ trigger.event.data.gate_name | default('Домофон') }}"
          apt: "{{ trigger.event.data.apartment | default('') }}"
      - action: notify.mobile_app_YOUR_PHONE
        data:
          title: "🔔 Звонок в домофон"
          message: "{{ gate }}{% if apt %} · кв. {{ apt }}{% endif %}"
          data:
            image: "/api/camera_proxy/camera.domofon_podezd"
            tag: "domru_doorbell"
            ttl: 0
            priority: high
            actions:
              - action: "DOMRU_OPEN_{{ place_id }}_{{ ac_id }}"
                title: "🔓 Открыть дверь"
              - action: "DOMRU_HANGUP"
                title: "📵 Сбросить"

  - alias: "Домофон: обработка кнопок пуша"
    mode: parallel
    triggers:
      - trigger: event
        event_type: mobile_app_notification_action
    actions:
      - choose:
          - conditions:
              - "{{ trigger.event.data.action is string and trigger.event.data.action.startswith('DOMRU_OPEN_') }}"
            sequence:
              - variables:
                  parts: "{{ trigger.event.data.action.split('_') }}"
              - action: rest_command.domru_open_door
                data:
                  place_id: "{{ parts[2] }}"
                  access_control_id: "{{ parts[3] }}"
          - conditions:
              - "{{ trigger.event.data.action == 'DOMRU_HANGUP' }}"
            sequence:
              - action: rest_command.domru_call_hangup
```

---

### 2. Yandex Station / «Алиса, открой дверь» + Chime Announcement

On an incoming doorbell ring, Yandex Station pauses playback, raises volume if quiet, announces the entrance name, plays `doorbell_ring.mp3`, and opens a 2-minute window for **«Алиса, открой дверь»** (which opens the ringing door) and **«Алиса, сброс»** (which hangs up the call via `/v2/calls/hangup`).

**Requires:**
1. [Yandex.Station](https://github.com/AlexxIT/YandexStation) integration in local mode (`media_player.YOUR_STATION`).
2. Upload a chime MP3 as `doorbell_ring.mp3` in **Media → My media**.
3. Create two silent scenarios in the **Дом с Алисой** app (`выполнить команду: ничего не делай`):
   - **«Домофон открыть»** — phrases «открой», «открой дверь»
   - **«Домофон отбой»** — phrase «сброс»

```yaml
timer:
  domru_voice_open:
    duration: "00:02:00"

input_text:
  domru_last_ring_target:
    name: "Домофон: последняя звонившая дверь (place:ac)"
    max: 128
    initial: ""

automation:
  - alias: "Домофон: объявление и мелодия на Яндекс Станции"
    mode: restart
    triggers:
      - trigger: event
        event_type: domru_doorbell_call
        event_data:
          event_type: ring
    actions:
      - variables:
          station: media_player.YOUR_STATION
          was_playing: "{{ is_state(station, 'playing') }}"
          prev_vol: "{{ state_attr(station, 'volume_level') | float(0.4) }}"
          gate: "{{ trigger.event.data.gate_name | default('Домофон') }}"
      - action: input_text.set_value
        target:
          entity_id: input_text.domru_last_ring_target
        data:
          value: "{{ trigger.event.data.place_id }}:{{ trigger.event.data.access_control_id }}"
      - action: timer.start
        target:
          entity_id: timer.domru_voice_open
      - if: "{{ was_playing }}"
        then:
          - action: media_player.media_pause
            target:
              entity_id: "{{ station }}"
      - if: "{{ prev_vol < 0.4 }}"
        then:
          - action: media_player.volume_set
            target:
              entity_id: "{{ station }}"
            data:
              volume_level: 0.4
      - action: media_player.play_media
        target:
          entity_id: "{{ station }}"
        data:
          media_content_type: text
          media_content_id: "Звонок в домофон. {{ gate }}"
      - delay: "00:00:03"
      - action: media_player.play_media
        target:
          entity_id: "{{ station }}"
        data:
          media_content_type: music
          media_content_id: "media-source://media_source/local/doorbell_ring.mp3"
      - wait_for_trigger:
          - trigger: event
            event_type: domru_doorbell_call
            event_data:
              event_type: ended
        timeout: "00:00:45"
      - action: media_player.media_stop
        target:
          entity_id: "{{ station }}"
      - if: "{{ prev_vol < 0.4 }}"
        then:
          - action: media_player.volume_set
            target:
              entity_id: "{{ station }}"
            data:
              volume_level: "{{ prev_vol }}"
      - if: "{{ was_playing }}"
        then:
          - action: yandex_station.send_command
            target:
              entity_id: "{{ station }}"
            data:
              command: play

  - alias: "Домофон: Алиса, открой дверь"
    triggers:
      - trigger: event
        event_type: yandex_scenario
        event_data:
          scenario_name: Домофон открыть
    actions:
      - variables:
          target: "{{ states('input_text.domru_last_ring_target') }}"
          speaker: "{{ trigger.event.data.entity_id | default('media_player.YOUR_STATION') }}"
      - if: "{{ is_state('timer.domru_voice_open', 'active') and ':' in target }}"
        then:
          - variables:
              parts: "{{ target.split(':') }}"
          - action: rest_command.domru_open_door
            data:
              place_id: "{{ parts[0] }}"
              access_control_id: "{{ parts[1] }}"
          - action: timer.cancel
            target:
              entity_id: timer.domru_voice_open
          - action: media_player.play_media
            target:
              entity_id: "{{ speaker }}"
            data:
              media_content_type: text
              media_content_id: "Открываю"
        else:
          - action: media_player.play_media
            target:
              entity_id: "{{ speaker }}"
            data:
              media_content_type: text
              media_content_id: "Сейчас никто не звонит в домофон"

  - alias: "Домофон: Алиса, сброс"
    triggers:
      - trigger: event
        event_type: yandex_scenario
        event_data:
          scenario_name: Домофон отбой
    actions:
      - action: rest_command.domru_call_hangup
        continue_on_error: true
```

---

### 3. Nighttime Do Not Disturb (DND) Schedule

Silences intercom calls overnight (`23:00` → `07:00`) via `POST /v2/places/{placeID}/dnd`, toggling both `DO_NOT_DISTURB_ROOT` and `INTERCOM_CALLS` in a single atomic request.

```yaml
automation:
  - alias: "Домофон: тихие часы включить (23:00)"
    triggers:
      - trigger: time
        at: "23:00:00"
    actions:
      - action: rest_command.domru_set_dnd
        data:
          place_id: YOUR_PLACE_ID
          root: true
          intercom: true

  - alias: "Домофон: тихие часы выключить (07:00)"
    triggers:
      - trigger: time
        at: "07:00:00"
    actions:
      - action: rest_command.domru_set_dnd
        data:
          place_id: YOUR_PLACE_ID
          root: false
          intercom: false
```

---

### 4. Low-Balance & Days-to-Block Reminder

Poll `GET /v2/places/{placeID}/finances` every hour with a Home Assistant `rest` integration sensor, then notify when the balance drops below 100 ₽ or fewer than 3 days remain before blocking.

```yaml
rest:
  - resource: "http://DOMRU_HOST:18000/v2/places/YOUR_PLACE_ID/finances"
    scan_interval: 3600
    # Uncomment if DOMRU_API_KEY is configured:
    # headers:
    #   X-API-Key: !secret domru_api_key
    sensor:
      - name: "Домофон баланс"
        unique_id: domru_place_YOUR_PLACE_ID_balance
        value_template: "{{ value_json.data.balance }}"
        unit_of_measurement: "₽"
        device_class: monetary
        json_attributes_path: "$.data"
        json_attributes:
          - amountSum
          - targetDate
          - company
          - blocked
          - daysToBlock
      - name: "Домофон дней до блокировки"
        unique_id: domru_place_YOUR_PLACE_ID_days_to_block
        value_template: "{{ value_json.data.daysToBlock }}"
        unit_of_measurement: "дн."

automation:
  - alias: "Домофон: напоминание о низком балансе"
    triggers:
      - trigger: numeric_state
        entity_id: sensor.domofon_balans
        below: 100
    conditions:
      - "{{ trigger.from_state is not none and is_number(trigger.from_state.state) }}"
    actions:
      - action: notify.mobile_app_YOUR_PHONE
        data:
          title: "💳 Домофон: мало средств"
          message: >-
            Баланс: {{ states('sensor.domofon_balans') }} ₽
            {%- if state_attr('sensor.domofon_balans', 'amountSum') %} (к оплате {{ state_attr('sensor.domofon_balans', 'amountSum') }} ₽){% endif %}.

  - alias: "Домофон: скоро блокировка договора"
    triggers:
      - trigger: numeric_state
        entity_id: sensor.domofon_dnei_do_blokirovki
        below: 3
    conditions:
      - "{{ trigger.from_state is not none and is_number(trigger.from_state.state) }}"
    actions:
      - action: notify.mobile_app_YOUR_PHONE
        data:
          title: "⚠️ Договор скоро заблокируют"
          message: "Осталось {{ states('sensor.domofon_dnei_do_blokirovki') }} дн. — пополните счёт."
```

---

### 5. Wall-Panel Incoming Call, Cameras & Event/Clip History Lovelace Cards

#### A. Multi-Camera & Door Unlock Panel (with optional WebRTC / `go2rtc`)

Add cameras (`camera.domofon_podezd`, courtyard/neighbor cameras) and quick door-open actions on one dashboard tab:

```yaml
title: Домофон и камеры
path: intercom
icon: mdi:cctv
cards:
  # Option 1: Built-in picture-glance card with one-tap unlock
  - type: picture-glance
    title: Подъезд
    camera_image: camera.domofon_podezd
    camera_view: live
    entities:
      - entity: sensor.domofon_balans
        icon: mdi:door-open
        name: Открыть дверь
        tap_action:
          action: perform-action
          perform_action: rest_command.domru_open_door
          data:
            place_id: YOUR_PLACE_ID
            access_control_id: YOUR_AC_ID

  # Option 2: Low-latency WebRTC + audio via AlexxIT/WebRTC + go2rtc (eg_<camera_id>)
  - type: custom:webrtc-camera
    url: eg_YOUR_CAMERA_ID
    title: Подъезд (live + звук)
    shortcuts:
      - name: Открыть дверь
        icon: mdi:door-open
        service: rest_command.domru_open_door
        service_data:
          place_id: YOUR_PLACE_ID
          access_control_id: YOUR_AC_ID
```

#### B. Wall-Panel Incoming Call Card (Active Call Video + Audio + Controls)

Track the live call phase via a trigger-based template sensor fed by `domru_doorbell_call`, show the combined `eg_intercom_call` video+audio stream and Answer / Open / Hangup buttons only while a call is ringing/active, and optionally wake a wall-mounted Android tablet straight to the **Домофон** Ingress screen (which includes two-way microphone talk and paginated event/MP4 clip playback):

```yaml
# configuration.yaml — live call phase sensor driven by domru_doorbell_call
template:
  - trigger:
      - trigger: event
        event_type: domru_doorbell_call
    sensor:
      - name: "Домофон статус вызова"
        unique_id: domru_call_phase
        state: "{{ trigger.event.data.event_type | default('idle') }}"
        attributes:
          place_id: "{{ trigger.event.data.place_id | default('') }}"
          access_control_id: "{{ trigger.event.data.access_control_id | default('') }}"
          gate_name: "{{ trigger.event.data.gate_name | default('') }}"
          call_id: "{{ trigger.event.data.call_id | default('') }}"
          go2rtc_stream: "{{ trigger.event.data.go2rtc_stream | default('eg_intercom_call') }}"
```

```yaml
# Lovelace card: shows automatically on incoming/active call
type: conditional
conditions:
  - condition: state
    entity: sensor.domofon_status_vyzova
    state_not:
      - idle
      - ended
      - error
      - unknown
      - unavailable
card:
  type: vertical-stack
  cards:
    - type: custom:webrtc-camera
      url: eg_intercom_call
      title: "🔔 Входящий вызов"
      muted: false
    - type: horizontal-stack
      cards:
        - type: button
          name: Ответить
          icon: mdi:phone
          tap_action:
            action: perform-action
            perform_action: rest_command.domru_call_answer
        - type: button
          name: Открыть дверь
          icon: mdi:door-open
          tap_action:
            action: perform-action
            perform_action: rest_command.domru_open_door
            data:
              place_id: YOUR_PLACE_ID
              access_control_id: YOUR_AC_ID
        - type: button
          name: Завершить
          icon: mdi:phone-hangup
          tap_action:
            action: perform-action
            perform_action: rest_command.domru_call_hangup
```

#### C. Embedded Full Call Screen, Microphone & Event/Clip History on a Wall Panel

Because `ad/domru` ships a full responsive Web UI with a live incoming-call overlay (Web Audio visitor playback + browser microphone uplink), DND switches, emergency codes, temporary passes, and paginated event history with inline MP4 clip & HLS archive playback, you can embed it directly on a wall-panel dashboard tab or open it automatically on an Android tablet (`command_webview`):

```yaml
# Lovelace wall-panel card (works in Home Assistant via Ingress or LAN URL)
type: iframe
url: "http://DOMRU_HOST:18000/"
aspect_ratio: "100%"
```

```yaml
# Optional: automatically open the Домофон sidebar panel on a wall tablet when a call rings
automation:
  - alias: "Домофон: открыть экран вызова на планшете"
    triggers:
      - trigger: event
        event_type: domru_doorbell_call
        event_data:
          event_type: ring
    actions:
      - action: notify.mobile_app_YOUR_TABLET
        data:
          message: "command_webview"
          data:
            command: "/domofon"
```

---

## Requirements & License

- **Go:** `1.27` or newer (for building from source).
- **Runtime (Docker / HA App):** `alpine:latest` with `ca-certificates` and `ffmpeg` (included in `ghcr.io/ad/domru`).
- **Issues & PRs:** Found a bug or missing feature? Open an issue or pull request at [ad/domru](https://github.com/ad/domru/issues).
- **License:** Released under the terms of the [MIT License](LICENSE).
