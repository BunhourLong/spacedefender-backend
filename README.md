# Space Defender backend

One Go process serves the room API over HTTPS and runs every room's match simulation behind a WebTransport endpoint (HTTP/3 over QUIC on UDP). TCP and UDP share one port, 8443 by default, so the same binary can later move to a host with a public UDP port unchanged.

## Play on this machine or the LAN

With `space-defender-frontend` checked out next to this repository:

```bash
go run . -static ../space-defender-frontend
```

The server prints the addresses to open, for example:

```
  open https://localhost:8443
  open https://192.168.0.106:8443
```

- **This machine:** open `https://localhost:8443`. Accept the certificate warning once per server start (Chrome: **Advanced → Proceed to localhost (unsafe)**).
- **Another device on the LAN:** open the printed `https://<LAN IP>:8443` address and accept the same warning (Chrome/Edge: **Advanced → Proceed**, Firefox: **Advanced → Accept the Risk and Continue**). On macOS, allow incoming connections if the firewall asks. TCP and UDP 8443 must both be reachable.
- One player chooses **Create room** and shares the six-character Room ID. Everyone else enters it under **Join by Room ID**. The lobby shows each seat's UDP datagram status; the host can start once datagrams are confirmed.

### Certificates without mkcert

The server generates an ECDSA P-256 certificate in memory at every start, valid for 13 days, for `localhost`, `127.0.0.1` and the machine's private LAN addresses. It returns the certificate's SHA-256 hash with each create/join response.

- **WebTransport** pins that hash with `serverCertificateHashes`, which browsers accept for self-signed ECDSA certificates valid for less than 14 days. No CA or trust store change is needed.
- **The page** comes from the same server over HTTPS. After a guest clicks through the certificate warning, the page is still a secure context, which WebTransport requires. Opening the game over plain `http://` on a LAN address would not be.

Limits: the warning returns after every restart because the certificate is new; Chrome, Edge and Firefox support certificate hashes, Safari's support is untested; the page and the game endpoint must share an origin (the server rejects other `Origin` headers). Internet hosting should use a CA-issued certificate instead, which removes both the warning and the need for hashes. See the `shortcut:` comments on `selfSigned` and `sameOrigin` in `main.go`.

## Protocol

| Request | Result |
|---------|--------|
| `POST /api/rooms` | `201 {room, seat, token, certHash, wt}`; `503 busy` at 256 rooms |
| `POST /api/rooms/{id}/join` body `{"token": ""}` | `200` same shape; `404 unknown`, `410 expired`, `409 full`. A known token returns the same seat. |
| `CONNECT /wt` (WebTransport) | first bidirectional stream: `{"t":"hello","room","token"}` attaches the session to its seat |
| `GET /healthz` | `204` |

After the hello, the stream carries newline-delimited JSON both ways: `start`, `fire` (input tick, input sequence, weapon, aim direction, charge), `reload`, `pickup`, `switch` and `leave` from the client; `room`, `run`, `spawn`, `shot`, `loadout`, `end`, `results` and `reject` from the server. Datagrams carry sequence-numbered movement and aim up at 30 Hz (each repeats the two previous inputs) and a snapshot down every tick, only to members of that room.

The server is authoritative on a fixed 30 Hz tick. It validates message sizes and rates, input ranges, sequence order, fire ticks (no more than 20 ticks old), fire rate, magazines, reloads, the held weapon, pickup reach and line of sight, and the host's right to start. It moves soldiers, resolves shots against targets, cover and other soldiers, and keeps scores, combos, the shared timer and results. Reconnect tokens are stored as SHA-256 hashes and compared in constant time. A disconnected seat keeps its score for `-seat-grace`; a room with nobody connected expires after `-empty-ttl`; the host role passes to the lowest connected seat when the host leaves.

Survival needs two to five connected players with confirmed datagrams. Send a host `start` with `mode: "survival"` and `map: "forest"` or `map: "future-forest"`. The `run` message includes the shared map seed. The server advances descent, shared braking (movement bit 32), terrain collision, player damage and the closing zone. Survival snapshots add the zone radius and each player's altitude, fall speed, health and braking state. A results message includes the winning seat, or `-1` for a draw. During survival, only previously admitted seats can rejoin.

Flags include `-addr` (`:8443`, port `0` picks one), `-static` (serve the browser client), `-seat-grace` (90s) and `-empty-ttl` (2m). `-run` (60s) is the length of a range run or the time until the survival zone closes. `-map-seed` pins the survival seed for repeatable sessions. Its default, `0`, chooses a fresh seed each round.

## Checks

```bash
go test -race -count=1 ./...
./scripts/test-server.sh
```

`./scripts/test-server.sh` needs Docker, Bash and curl. It checks Go formatting, runs vet and all Go package tests in the image build, starts the server with TCP and UDP 8443 published on loopback ports, and checks `GET /healthz` (204), a room create and join exchange and the 404 for an unknown room. A second container from the same image then runs `server probe`: it dials the published UDP port over WebTransport, pins the certificate hash, starts the run as host, walks with input datagrams until a snapshot confirms the move, and fires a confirmed shot. The script removes the test container on exit.

GitHub Actions runs this same check on pushes, pull requests and merge queues. Merging a PR pushes the resulting commit to the base branch, which starts a fresh test server for that commit. The test server lives only for the duration of the job. GitHub's repository setting automatically deletes eligible merged PR branches. On plans with private branch protection, require the `Docker test server` status check on `main` before merging. The check runs independently of this repository setting.
