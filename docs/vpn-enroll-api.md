# miPhone WireGuard enrollment API

## Flow

1. Tenant admin creates a provisioning **code** in the web admin for a specific
   extension (or a generic device). Admin UI shows the code **once** and
   renders a QR that encodes:

   ```json
   {
     "url":   "https://td1.tekomi.vn/pbx-admin/api/vpn/enroll",
     "code":  "G6K-7FD-9ZQ",
     "ext":   "1099",
     "tenant": "demo"
   }
   ```

   The code is valid for **15 minutes** and **single-use**.

2. The miPhone app **generates a WireGuard keypair on-device**. The private key
   **never leaves the device**.

3. The app `POST`s:

   ```
   POST https://td1.tekomi.vn/pbx-admin/api/vpn/enroll
   Content-Type: application/json
   X-Device-Name: iPhone15-Trung        (optional, labels the peer in admin UI)

   {
     "code":        "G6K-7FD-9ZQ",
     "public_key":  "p3Yw...aXE4="   // 32-byte base64 X25519 pub key
   }
   ```

4. Server response (**200 OK**):

   ```json
   {
     "assigned_ip":       "10.99.0.17/32",
     "server_public_key": "qTJM...=",
     "endpoint":          "43.240.117.122:51820",
     "allowed_ips":       "10.99.0.1/32",
     "dns":               "1.1.1.1",
     "persistent_keepalive_sec": 25,
     "sip": {
       "server":      "10.99.0.1",
       "udp_port":    5060,
       "tcp_port":    5060,
       "tls_port":    5061,
       "tenant_slug": "demo",
       "ext_number":  "1099",
       "sip_domain":  "td1.tekomi.vn"
     }
   }
   ```

   The device constructs its own `wg-quick` config from the response — it
   already has the private key.

## Error responses

| HTTP | `error` string             | When                                           |
|------|----------------------------|------------------------------------------------|
| 400  | `bad_request`              | body not JSON / missing fields                 |
| 400  | `invalid_public_key`       | base64 decode fails / not 32 bytes             |
| 404  | `code_not_found`           | code never existed                             |
| 410  | `code_expired`             | code older than 15 minutes                     |
| 410  | `code_already_used`        | one-shot code consumed                         |
| 403  | `vpn_disabled_for_tenant`  | `tenants.vpn_peers_max = 0` for this tenant   |
| 409  | `vpn_quota_reached`        | active peers already at tenant quota           |
| 500  | `assignment_failed`        | IP pool exhausted / wg push failed              |
| 429  | `rate_limited`             | too many enroll attempts from this client IP   |

Rate limit: **10 attempts / minute / src IP**, **5 attempts / code**.

## Fallback: admin-generated config (web only)

If a user cannot run the app flow (e.g., provisioning a dedicated router), a
tenant admin can `POST /api/tenants/:id/vpn/peers/generate` which returns a
**full** `wg-quick` .conf text **once** (including a fresh server-side private
key) — after the HTTP response the server **discards** the private key. The
admin downloads or scans a QR with the .conf content. Shown as one-time banner.

## Revocation

```
DELETE /api/tenants/:id/vpn/peers/:peer_id
```

Removes the peer from `wg0` immediately (`wg set wg0 peer <pub> remove`) and
marks `vpn_peers.revoked_at = now()`. The client silently loses the tunnel on
next handshake attempt.

## Online status

`GET /api/tenants/:id/vpn/peers` returns per-peer `last_handshake` (polled
from `wg show wg0 dump` on the server, cached ~30 s). A peer is "online" if
the last handshake is within the last ~3 minutes.

## Notes for app teams

- **Split-tunnel only**: `allowed_ips = "10.99.0.1/32"`. The app MUST NOT route
  the user's whole internet through the VPN (unsafe for battery, bandwidth,
  and privacy).
- The SIP account the app uses over the tunnel is unchanged — same
  username/password the app already has — only the server host switches to
  `10.99.0.1` (or `td1.tekomi.vn` with a local /etc/hosts override) and port
  5060/5061.
- `persistent_keepalive_sec = 25` is enforced on the server side; the app is
  free to set its own if higher.
- Private key storage: Keychain (iOS) / KeyStore (Android).
- The STD variant and TLS variant of miPhone don't need this API; only the
  "VPN variant" with the WireGuard toggle does.
