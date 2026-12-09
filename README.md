[![License](https://img.shields.io/badge/license-Apache%202-blue.svg)](https://opensource.org/licenses/Apache-2.0)
[![Go](https://github.com/sekiguchi-nagisa/fitbit-dump/actions/workflows/go.yml/badge.svg)](https://github.com/sekiguchi-nagisa/fitbit-dump/actions/workflows/go.yml)

# fitbit-dump

dump fitbit data from [Google Health API](https://developers.google.com/health) into a sqlite3 database

## Migration from the Fitbit Web API

The Fitbit Web API is deprecated. This tool now uses the Google Health API, which is
its successor. Steps are fetched with the `dailyRollUp` endpoint and saved into the
`steps` table in the same format as before (`day` TEXT, `steps` INTEGER).

## Setup

1. Create a Google Cloud project and enable the **Google Health API**.
2. Create an OAuth 2.0 Client ID, following the
   [setup guide](https://developers.google.com/health/setup). Add the scopes you need
   on the **Data Access** page, and the Google Accounts you sign in with to the
   **Test users** list while the OAuth consent screen stays in "Testing".

   A **Desktop app** client accepts any loopback redirect URI, so `auth` works as is.
   A **Web application** client needs the exact redirect URI registered, e.g.
   `http://127.0.0.1:8123/`, which is passed as `auth --port 8123`.
3. Create the access token JSON with `fitbit-dump auth` (see
   [Re-authentication](#re-authentication)), or with any other OAuth 2.0 client.

### Access token JSON

The `-e`/`--env` flag reads a JSON file in this format.

```json
{
  "client_id": "xxx.apps.googleusercontent.com",
  "client_secret": "xxx",
  "access_token": "ya29.xxx",
  "token_type": "Bearer",
  "refresh_token": "1//xxx",
  "expiry": "2026-11-23T20:00:00Z",
  "scope": "https://www.googleapis.com/auth/googlehealth.activity_and_fitness.readonly"
}
```

Only `access_token` is required. Setting `refresh_token`, `client_id` and
`client_secret` too enables automatic refresh: the access token is then refreshed on
every run, because the `expiry` recorded in the JSON is not necessarily the expiry
known to the server. `expiry` (RFC 3339) is rewritten after each refresh and is not
used to decide whether to refresh. Without `refresh_token` the access token is used
as is, and a 401 from the API is only reported as an error; with it, the access token
is refreshed once more and the request is retried.

## Usage

```sh
fitbit-dump -e token.json -o db.sqlite3 -d 1m
```

| Flag | Description |
|---|---|
| `-e`, `--env` | access token JSON file |
| `-o`, `--output` | output sqlite3 file |
| `-d`, `--duration` | duration to fetch (`1d`, `1w`, `1m`, `1y`). Default: `1m` |
| `--debug` | print requests and responses |

`dump` is the default command, so `fitbit-dump -e ... -o ...` and
`fitbit-dump dump -e ... -o ...` are the same.

## Re-authentication

While the OAuth consent screen is in "Testing", a refresh token expires 7 days after
consent — not 7 days after the last use, so running daily does not extend it. The
long-term fix is to publish the app (**In production**). Until then, replace the
token with `auth`:

```sh
fitbit-dump auth -e token.json
```

| Flag | Description |
|---|---|
| `--client-id` | client ID. Default: `client_id` in the access token JSON |
| `--client-secret` | client secret. Default: `client_secret` in the token JSON |
| `--scope` | scopes separated by spaces. Default: `scope` in the token JSON |
| `--port` | port of the loopback redirect URI. Default: `0` (a free port) |
| `--no-browser` | never open a browser, and also accept the redirected URL on stdin |

The authorization URL is always printed, so any of these work on a server:

```sh
# A: authorize on a PC, copy the file over
fitbit-dump auth -e token.json
scp token.json server:/etc/fitbit-dump/token.json

# B: authorize on the server, paste the redirected URL into the terminal
fitbit-dump auth -e token.json --no-browser

# C: authorize on the server, forward the loopback port
fitbit-dump auth -e token.json --no-browser --port 8123
ssh -L 8123:127.0.0.1:8123 server   # on the PC, then open the printed URL
```

In B the browser ends up on `http://127.0.0.1:<port>/?code=...`, where nothing
listens. Copy the whole URL from the address bar and paste it into the waiting
terminal. The `state` is checked, so a URL from an older invocation is rejected.