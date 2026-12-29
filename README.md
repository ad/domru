<br/>
<p align="center">
    <a href="https://github.com/ad/domru/blob/master/LICENSE" target="_blank">
        <img src="https://img.shields.io/github/license/ad/domru" alt="GitHub license">
    </a>
    <a href="https://github.com/ad/domru/actions" target="_blank">
        <img src="https://img.shields.io/github/actions/workflow/status/ad/domru/go.yml?branch=master" alt="GitHub actions status">
    </a>
</p>

**ad/domru** is inspired by [alexmorbo/domru](https://github.com/alexmorbo/domru), web server what allows you to control your domofon (with single- and multi-account support).

## 🚀&nbsp; Home Assistant App (Add-on)

This repository is a Home Assistant **App (Add-on)** repository (not a Marketplace / HACS integration).

1. In Home Assistant OS, open **Settings → Apps → App Store** *(in older versions: **Settings → Add-ons → Add-on Store**)*.
2. Click **⋮** (top-right menu) → **Repositories**.
3. Add `https://github.com/ad/domru` and install **Domofon**.

If you run Home Assistant Container / Core (without Supervisor), run `ghcr.io/ad/domru:latest` via Docker below.

## 🚀&nbsp; Installation and running

```shell
go get -u github.com/ad/domru
```

```shell
cp example.accounts.json accounts.json
domru -config=accounts.json -login=1234567890 -operator=2 -token=... -refresh=... -port=18000
```

## 🚀&nbsp; Or Docker

```shell
cp example.accounts.json accounts.json
make build

docker run --name domru --rm -p 8080:18000 -e DOMRU_PORT=18000 -v $(pwd)/accounts.json:/share/domofon/account.json danielapatin/domru:latest
open http://localhost:8080/login

enter phone number in format 79xxxxxxxxx
choose your address
enter sms code — the account is saved automatically and you will be redirected to /
use "+ Добавить аккаунт" on / to authorize additional accounts
```

Existing single-account `/share/domofon/account.json` files are automatically migrated to the multi-account format while keeping backward compatibility for existing endpoints and Home Assistant configurations.

## 🚀&nbsp; Or Docker Compose
```
docker-compose up

the following instructions are the same
```

And open in browser [http://localhost:8080/snapshot](http://localhost:8080/snapshot)

## Docker image
You can find docker image in packages section of this github repository or pull it using `docker pull ghcr.io/ad/domru:latest`

## Endpoints and methods

All action and data endpoints default to the primary account (or automatically match the account that owns `placeID`/`cameraID`) and accept an optional `accountID` query parameter to target a specific account. `/cameras`, `/places`, and `/finances` also accept `accountID=all` (or `all=1`) to return aggregated data across all enabled accounts.

| Endpoint | Method | Description |
| --- | --- | --- |
| `/` | GET | Main multi-account interface and Home Assistant config |
| `/login` | GET/POST | Auth interface to add/re-authorize an account |
| `/login/address` | GET/POST | Request SMS code for selected `phone`, `index`, and `session` |
| `/sms` | POST | Confirm SMS `code` and save account |
| `/accounts` | GET/POST | List configured accounts (JSON, without tokens) / add account |
| `/accounts/{id}` | GET/PUT/DELETE | Get, update, or delete an account |
| `/accounts/{id}/enable` | POST | Enable an account |
| `/accounts/{id}/disable` | POST | Disable an account |
| `/accounts/{id}/primary` | POST | Set an enabled account as primary |
| `/cameras` | GET | Get list of cameras (`?accountID=<id>` or `?accountID=all`) |
| `/door` | GET/POST | Open door by `placeID` and `accessControlID` (optional `accountID`) |
| `/events` | GET | Get list of events by `placeID` (optional `accountID`) |
| `/events/last` | GET | Get last event by `placeID` (optional `accountID`) |
| `/finances` | GET | Get finance info (`?accountID=<id>` or `?accountID=all`) |
| `/operators` | GET | Get operators list |
| `/places` | GET | Get places list (`?accountID=<id>` or `?accountID=all`) |
| `/snapshot` | GET | Get snapshot by `placeID` and `accessControlID` (optional `accountID`) |
| `/stream` | GET | Get link to stream by `cameraID`, optional `placeID` (entrance) and `accountID` |


## 🤝&nbsp; Found a bug? Missing a specific feature?

Feel free to **file a new issue** with a respective title and description on the [ad/domru](https://github.com/ad/domru/issues) repository. If you already found a solution to your problem, **we would love to review your pull request**!

## ✅&nbsp; Requirements

Requires a **Go version higher or equal to 1.27**.

## 📘&nbsp; License

Released under the terms of the [MIT License](LICENSE).
