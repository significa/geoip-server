# GeoIP Server

Small IP geolocation API backed by the MaxMind GeoLite2 database. The database is downloaded at startup and refreshed periodically.

Originally forked from [FarhadF/geoip-server](https://github.com/FarhadF/geoip-server).

## API

- `GET /geoip/{ip}`: look up a specific IPv4 or IPv6 address.
- `GET /geoip`: look up the caller's IP (see [Client IP](#client-ip)).
- `GET /healthz`: health check, empty `200` response.

`/geoip` is the default `ROUTE_PREFIX`.

```sh
curl http://localhost:8080/geoip/81.193.0.1
curl http://localhost:8080/geoip/2a09:9280:1::61:48a4
curl http://localhost:8080/geoip
```

Every key is always present. Values the database does not have are `null`:

```json
{
  "ip": "2a09:9280:1::61:48a4",
  "country_code": "DE",
  "country_name": "Germany",
  "continent": "Europe",
  "region_code": null,
  "region_name": null,
  "city": null,
  "zip_code": null,
  "time_zone": "Europe/Berlin",
  "latitude": 51.2993,
  "longitude": 9.491,
  "metro_code": null
}
```

An invalid IP returns `400 {"error":"Invalid IP address"}`.

## Configuration

Set environment variables; each has an equivalent command-line flag, which takes precedence.

| Env | Flag | Default | Description |
|---|---|---|---|
| `MAXMIND_ACCOUNT_ID` | `--account-id` | required | MaxMind account ID |
| `MAXMIND_LICENSE` | `--license` | required | MaxMind license key |
| `MAXMIND_EDITION` | `--edition` | `GeoLite2-City` | Database edition |
| `ALLOWED_ORIGINS` | `--allowed-origins` | none | Comma-separated CORS origins, or `*` |
| `IP_HEADER` | `--ip-header` | `X-Forwarded-For` | Header holding the client IP |
| `UPDATE_INTERVAL_HOURS` | `--update-interval` | `24` | Hours between database refreshes |
| `ROUTE_PREFIX` | `--route-prefix` | `/geoip` | Path prefix for the lookup endpoints |
| `BIND_IP` | `--bindip` | `0.0.0.0` | Address to bind to |
| `PORT` | `--port` | `8080` | Port to listen on |

Get the MaxMind credentials by [signing up for GeoLite2](https://dev.maxmind.com/geoip/geolite2-free-geolocation-data) and creating a license key under Account > Manage License Keys.

### Client IP

For `GET /geoip` and the request log, the client IP comes from the `IP_HEADER` header. When the header holds a comma-separated list, as `X-Forwarded-For` does, the first entry (the one closest to the client) is used. If the header is missing or invalid, the TCP peer address is used.

The first `X-Forwarded-For` entry can be set by the client. Behind a proxy that sets its own header, use that one instead: `Fly-Client-IP` on Fly.io, `CF-Connecting-IP` behind Cloudflare.

## Logging

JSON logs on stdout. Each lookup request logs one line with `method`, `path`, `status`, `duration_ms`, `source_ip`, `remote_addr`, `origin`, `referer`, `user_agent` and `lookup_ip`. `/healthz` is not logged.

## Running

```sh
# From source (Go 1.27+)
MAXMIND_ACCOUNT_ID=... MAXMIND_LICENSE=... go run .

# Docker
docker build -t geoip-server .
docker run -p 8080:8080 -e MAXMIND_ACCOUNT_ID=... -e MAXMIND_LICENSE=... geoip-server

# Tests
go test ./...
```

## CI

`.github/workflows/ci.yaml` runs `go vet`, tests and govulncheck, then builds the image for amd64 and arm64 with [`significa/actions` `docker-image`](https://github.com/significa/actions/blob/main/docs/docker-image.md) and pushes it to `ghcr.io/significa/geoip-server`:

- push to `master`: tags `master` and `sha-<short sha>`
- pull request from this repo: tag `pr-<number>`
- published release `vX.Y.Z`: tags `X.Y.Z`, `X.Y`, `X`

The version (release tag, or `0.0.1-<sha>` otherwise) is baked in and logged at startup.

## Deploying

Deployed on Fly.io as `significa-geoip`; see `fly.toml`. The MaxMind credentials and `ALLOWED_ORIGINS` are Fly secrets.

```sh
fly deploy
```

To roll back to the 2023 image: `fly deploy --image ghcr.io/tofran/geoip-server:0.0.1-backup`. That image has the same digest as Fly release v15.
