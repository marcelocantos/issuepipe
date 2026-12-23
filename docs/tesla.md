# Tesla Fleet Telemetry on issuepipe

issuepipe also receives the owner's cars' Fleet Telemetry stream and keeps
each field's latest value in `car.db`, a sqlpipe Master. The owner's Mac
(Jevons) is its one replica. Nothing here sends commands to a car.

```
car ──mTLS, raw TCP :4443──▶ issuepipe (Fly) ── car.db (sqlpipe Master)
                                                   │ POST /v1/pipe/car
                                                   ▼  (Bearer, long poll)
                                     Jevons on the Mac (replica) ──▶ pads
```

## Pieces

| Piece | Where | What |
|---|---|---|
| Public key | `GET /.well-known/appspecific/com.tesla.3p.public-key.pem` | The Fleet API app's command-signing key (prime256v1). Tesla reads it from the app's registered domain. The private half is only in the owner's login keychain. |
| Telemetry listener | `internal/tesla/telemetry.go`, `TESLA_TELEMETRY_ADDR` (`:8443`), public port 4443 | Terminates the car's mutual TLS itself: the client certificate must chain to Tesla's vehicle CAs (`tesla_prod_ca.crt`, copied from teslamotors/fleet-telemetry) and name a VIN on `TESLA_VINS`. Records are decoded with fleet-telemetry's own `telemetry`, `messages` and `protos` packages and acknowledged as Tesla's server does. |
| `car.db` | `internal/tesla/store.go`, `$DATA_DIR/car.db` | `vehicle` (one row per VIN: connected, seen_at) and `signal` (one row per VIN and field: kind, value, the car's time). A row is rewritten only when its value changes. |
| Pipe | `internal/tesla/pipe.go`, `POST /v1/pipe/car` | The sqlpipe exchange for the one replica holding `JEVONS_CAR_TOKEN`. A request with nothing to say waits up to 25 s for the next change. No token configured: 404. **One follower at a time**: `car.db` has one queue of changes, so a second follower would take changes the first never sees. The follower names itself in an `X-Follower` header; while another is mid-request or ended its last request under 10 s ago, a different one gets `409` and a log line. |

## The public port

Port 4443 accepts a TCP connection from anyone, so everything before the
car's certificate is checked is bounded:

- At most **64 open connections** in the process (`netutil.LimitListener`,
  below TLS, so a place is held from accept to close), and
  `[services.concurrency]` in `fly.toml` holds the same 64 at Fly's proxy.
  The webhook service has its own `[services.concurrency]`, so neither
  uses the other's allowance, and the two are separate listeners in the
  process. The kernel queues the rest at no cost to the process.
- A new connection has **10 s** for its TLS handshake and request headers
  (`ReadHeaderTimeout`, which net/http also uses as the handshake limit);
  a silent one is closed and its place freed. `IdleTimeout` is 60 s.
- After authentication, at most 8 sockets in all and 3 per car. A car
  that connects again at its bound has its **oldest** socket closed for
  the new one, rather than being refused: an old socket gone silent behind
  a NAT would otherwise lock the car out until it timed out.
- Fly's `proxy_proto` handler (v2) puts the client's address in front of
  the TLS bytes (`TESLA_TELEMETRY_PROXY_PROTO=v2`, set in `fly.toml` with
  the handler; the two must match). The startup log line says which mode
  is on. Every connection must open with a **v2** header (none, or a v1
  text header, is closed unread), and a header is believed only from a
  peer in Fly's proxy range (172.16.0.0/12; the proxy was seen connecting
  from 172.16.5.10) or loopback; a connection from anywhere else is dropped at
  accept and counted in a log line that names the peer. The default can be
  replaced with `TESLA_TELEMETRY_PROXY_PEERS` (comma-separated CIDR ranges
  or addresses; `fly secrets set` or `fly.toml` `[env]`); a bad entry
  switches the listener off with a loud line, and the startup mode line
  names the peers in force. It does not tell Fly's proxy from
  another app on the same private network. One client address holds at
  most **6** connections (an IPv6 client is one address per /64, since a
  host owns the whole /64); beyond that a connection is closed as soon as
  its header is read, freeing its place.
- Log lines a stranger can make (handshake failures, a car not on the
  allowlist) are held to 5 a minute each, with a count of the rest. The
  refusal log gives a running count, never a VIN.
- A flood from many addresses can still make a car wait for one of the
  64 places; the car retries on its own schedule.
- A record's field numbers this build does not know are skipped, and a
  row with an odd name, an unknown kind or text over 1 KiB is not stored.
- `connected` is counted per car: a car that reconnects before its old
  socket times out stays connected when the old one closes, and any record
  marks it connected.

## Fly

- `fly.toml` adds a `[[services]]` block for internal port 8443 with
  **no handlers**: Fly's proxy passes the TCP bytes through and never sees
  the TLS. Fly allows a raw TCP service only on a **dedicated IPv4**
  (`fly ips allocate-v4 -a issuepipe`, US$2 a month); the shared IPv4
  carries only the http/tls handlers on 80/443. IPv6 works without it,
  but a car on a mobile network cannot be assumed to have IPv6.
- The machine stays on (`auto_stop_machines = "off"`): a stopped machine
  cannot be woken by a car's raw TCP connection reliably, and the car
  only retries on its own schedule.
- Secrets (all set with `tools/tesla-secrets stage`, never typed):
  `TESLA_TELEMETRY_CERT`, `TESLA_TELEMETRY_KEY`, `TESLA_VINS`,
  `JEVONS_CAR_TOKEN`. Without the certificate pair the listener does not
  start and the rest of issuepipe runs as before.
- **A Tesla fault never stops the webhooks.** A wrong setting (a lone
  certificate or key, no VINs, a short token), a certificate that does not
  parse, a busy port, an unopenable `car.db` or a listener that fails
  later each switch the Tesla part off with a `TESLA DISABLED (webhooks
  unaffected): …` log line, and the process keeps serving GitHub.

## Certificates

The car checks the server's certificate against the CA given in its
telemetry config (`ca`), so the server certificate comes from a private
CA made by `tools/tesla-secrets gen`. The CA certificate is public
(`deploy/tesla-telemetry-ca.pem`); its key was discarded after signing.
The server certificate names `tesla.marcelocantos.com` and
`issuepipe.fly.dev`; the config's `hostname` is `issuepipe.fly.dev`, the
app's registered domain (the owner chose no custom domain, 2026-12-23).

## Configuring a car

After the virtual key is paired, the car is told where to stream with
`POST /api/1/vehicles/fleet_telemetry_config`, sent through Tesla's
`tesla-http-proxy` on the Mac (it signs the config with the app's private
key from the keychain). The body is `deploy/fleet-telemetry-config.json`
with `vins`, `ca` (the CA certificate) and `exp` filled in. The fields are
the trip, battery and charging set Jevons uses; Location and the
destination's coordinates stay on the Mac. `minimum_delta` and the
intervals are Tesla's documented options and were not tested against a
car yet.

## Not here

- Commands (navigation and so on) go from the Mac through
  `tesla-http-proxy`, never from Fly. The private key never leaves the
  owner's keychain.
- Polling the Fleet API (`vehicle_data`, `vehicle_data_cached`) is the
  Mac's, with the owner's OAuth token in its keychain.
