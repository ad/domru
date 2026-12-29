# Domofon

Web server and Home Assistant app for controlling Dom.ru intercoms (cameras, snapshots, streams, events, and door unlock) with single- and multi-account support.

## Configuration

1. Start the **Domofon** app.
2. Open the Web UI (via **Open Web UI** / sidebar panel **Домофон**, or `http://<homeassistant>:18000/login`).
3. Enter your phone number (`79xxxxxxxxx`), choose your address, and confirm the SMS code.
4. Authorized accounts are stored in `/share/domofon/account.json`.

See the full endpoint list and Home Assistant configuration examples in the [repository README](https://github.com/ad/domru#readme).
