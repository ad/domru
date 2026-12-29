# Domofon

Web server and Home Assistant app (add-on) for **Дом.ру («Умный Дом.ру»)** and **Электронный город («Мой Дом»)** intercoms and cameras, with multi-account support, real-time FCM doorbell push notifications, SIP two-way audio, `go2rtc` RTSP publishing, archive/clip playback, DND, emergency codes, and guest access.

## Setup

1. Install the app from **Settings → Apps → App Store → ⋮ → Repositories** (not Marketplace / HACS) by adding `https://github.com/ad/domru`, then start **Domofon**.
2. Open the Web UI via **Open Web UI** / sidebar panel **Домофон** (Ingress), or directly at `http://<homeassistant>:18000/login`.
3. Sign in with:
   - **Phone number or contract number** (10- or 11-digit phone, or contract ID) — automatically detects **password** vs **SMS** flow and auto-selects single contracts.
   - Or the **Токен (Access Token)** tab if you already have a token.
4. Authorized accounts and global runtime settings (`go2rtc`, notifications, optional API key) are persisted in `/share/domofon/account.json`.

## Key Features in v0.5.1

- **Real-time doorbell events (`domru_doorbell_call`):** Built-in FCM push listener automatically forwards incoming call and call-state events to Home Assistant Core via `homeassistant_api: true` (as well as SSE `/v2/events/stream`, WebSocket `/v2/ws`, and an optional signed webhook).
- **Two-way voice calls (SIP):** Open the **Домофон** sidebar panel during a call to see the visitor, answer, talk via browser microphone, open the door (which also hangs up the panel), or hang up.
  - *Note:* Browsers require **HTTPS** (or Home Assistant Ingress over HTTPS / Nabu Casa) to allow microphone access (`getUserMedia`).
- **Optional `go2rtc` / Frigate RTSP:** Configure `go2rtc` in the Web UI under **Настройки интеграции** to get audio-enabled camera streams (`eg_<camera_id>`), combined call video+audio (`eg_intercom_call`), and opt-in `keep_warm` preload for Frigate/NVR.
- **Full v2 REST API + legacy v1 compatibility:** Existing `/door`, `/snapshot`, `/stream`, `/cameras`, `/places`, `/events`, `/finances`, and `/accounts` endpoints remain backward compatible alongside `/v2/...`.
- **Optional `/v2/...` API key:** Set an API key in the Web UI (or `DOMRU_API_KEY`) to require `Authorization: Bearer <key>` or `X-API-Key: <key>` for LAN requests while keeping Home Assistant Ingress working seamlessly.

See the full `/v2/...` API reference, environment variables, `go2rtc`/Frigate guide, and ready-to-copy Home Assistant YAML automations and Lovelace cards in the [repository README](https://github.com/ad/domru#readme).
