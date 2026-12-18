# miPhone WireGuard enrollment API

Endpoint `POST https://td1.tekomi.vn/pbx-admin/api/vpn/enroll` is live and
rate-limited at 10 req/min/src-IP (nginx) + 10 req/min/src-IP (app). It is the
only path the "vpn variant" of miPhone needs; `std` and `tls` variants do not
use it.

## Flow

1. Admin or end user (portal) generates a provisioning **code** (15 min TTL,
   single-use). Admin UI renders a QR with this JSON:

   ```json
   {
     "url":   "https://td1.tekomi.vn/pbx-admin/api/vpn/enroll",
     "code":  "G6K-7FD-9ZQ",
     "ext":   "1099",
     "tenant": "demo"
   }
   ```

2. miPhone generates an X25519 keypair on-device. **Private key never leaves
   the device.**

3. App POSTs:

   ```
   POST https://td1.tekomi.vn/pbx-admin/api/vpn/enroll
   Content-Type: application/json
   X-Device-Name: iPhone15-Trung    (optional, labels the peer in admin UI)

   { "code": "G6K-7FD-9ZQ",
     "public_key": "p3Yw...aXE4=" }
   ```

4. Server response (200 OK). Fields are **mirrored at top level AND under
   `wireguard`/`sip`** so either parse path works. `address` is the client
   CIDR; `allowed_ips` is the server-side half (what the client routes into
   the tunnel — split-tunnel 10.99.0.1/32 only). A ready `wg-quick` text is
   emitted in `config` with the Address/Endpoint/PublicKey filled but **no
   PrivateKey** (the app fills that line locally).

   ```json
   {
     "address":            "10.99.0.17/32",
     "assigned_ip":        "10.99.0.17/32",
     "server_public_key":  "qTJM...=",
     "endpoint":           "43.240.117.122:51820",
     "allowed_ips":        "10.99.0.1/32",
     "dns":                "1.1.1.1",
     "persistent_keepalive": 25,
     "persistent_keepalive_sec": 25,

     "sip_host":      "10.99.0.1",
     "sip_transport": "tcp",
     "sip_port":      5060,
     "domain":        "td1.tekomi.vn",
     "ext":           "1099",

     "wireguard": {
       "address":              "10.99.0.17/32",
       "server_public_key":    "qTJM...=",
       "endpoint":             "43.240.117.122:51820",
       "allowed_ips":          "10.99.0.1/32",
       "dns":                  "1.1.1.1",
       "persistent_keepalive": 25
     },
     "sip": {
       "server":      "10.99.0.1",
       "host":        "10.99.0.1",
       "udp_port":    5060,
       "tcp_port":    5060,
       "tls_port":    5061,
       "transport":   "tcp",
       "port":        5060,
       "tenant_slug": "demo",
       "ext_number":  "1099",
       "ext":         "1099",
       "sip_domain":  "td1.tekomi.vn",
       "domain":      "td1.tekomi.vn"
     },

     "config": "[Interface]\nAddress = 10.99.0.17/32\nDNS = 1.1.1.1\n\n[Peer]\nPublicKey = qTJM...=\nEndpoint = 43.240.117.122:51820\nAllowedIPs = 10.99.0.1/32\nPersistentKeepalive = 25\n"
   }
   ```

## REGISTER in the VPN (important)

In the `vpn` variant, the tunnel is UP before the SIP core starts (even when
woken by FCM). liblinphone's REGISTER takes its R-URI from the account server
address and **skips the Route header for REGISTER**. So REGISTER has:

- R-URI: `sip:10.99.0.1;transport=tcp`
- From/To: `sip:1099@td1.tekomi.vn`

The server treats this correctly:
- OpenSIPS aliases both `10.99.0.1` and `td1.tekomi.vn` as local — `loose_route()`/myself match.
- Tenant/realm selection uses the **To-URI host** (`td1.tekomi.vn`), not the R-URI host.
- FS stores the contact (source IP 10.99.0.x) in its location DB, and
  miphone-pushgw reads it from FS ESL and routes inbound bridges to that
  contact. Push → ESL → OpenSIPS → VPN contact works unchanged.

Use **UDP or TCP** inside the VPN, not TLS (the td1.tekomi.vn cert does not
match the 10.99.0.1 IP). Outside the VPN use TLS 5061 + SRTP as before.

## Error responses

| HTTP | `error`                     | When |
|------|-----------------------------|------|
| 400  | `bad_request`               | body not JSON / missing fields |
| 400  | `invalid_public_key`        | base64 decode fails / not 32 bytes |
| 404  | `code_not_found`            | code never existed |
| 410  | `code_expired`              | code older than 15 minutes |
| 410  | `code_already_used`         | single-shot code consumed |
| 403  | `vpn_disabled_for_tenant`   | tenant `vpn_peers_max = 0` |
| 409  | `vpn_quota_reached`         | tenant peer quota full |
| 429  | `rate_limited`              | >10 attempts/min/IP |
| 500  | `assignment_failed`         | IP pool exhausted or wg push failed |

Error bodies never disclose tenant names or peer identifiers beyond what the
caller already supplied.

## Fallback: admin-generated .conf (web only)

Admin UI → VPN tab → **Tạo .conf (fallback)** calls
`POST /api/tenants/:id/vpn/peers/generate`. Returns full `wg-quick` text,
**including a server-generated PrivateKey**, exactly **once**. After the HTTP
response, the server discards that PrivateKey. Used for devices that cannot
run the app enroll flow (routers, shared appliances).

## Revocation

`DELETE /api/tenants/:id/vpn/peers/:peer_id` — removes the peer from `wg0`
immediately (`wg set wg0 peer <pub> remove`) and sets `vpn_peers.revoked_at`.
Client loses the tunnel on next handshake attempt.

## Online status

`GET /api/tenants/:id/vpn/peers` returns each peer with:

- `last_handshake` — persisted from `wg show wg0 dump`, refreshed every ~45 s
- `online: true` if `last_handshake < now - 3 min`

## Notes for the app

- **Split-tunnel only.** `allowed_ips` from the server is `10.99.0.1/32`.
  Never route the user's full internet through this tunnel.
- The SIP account the app uses over the tunnel is unchanged — same
  username/password. Only the server host switches to `10.99.0.1` (or
  `td1.tekomi.vn` with an in-app /etc/hosts override) and port 5060/5061.
- `persistent_keepalive = 25` is the server-side baseline; the app may set
  higher.
- Private key storage: Keychain (iOS) / KeyStore (Android), never on disk
  plain text.
- Firebase: `vpn` variant uses `vn.tekomi.miphone.vpn` — register a separate
  Firebase app for that package.
