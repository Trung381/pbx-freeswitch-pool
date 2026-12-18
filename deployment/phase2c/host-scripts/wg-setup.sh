#!/bin/bash
# Phase 2i WireGuard server bootstrap.
#   - Creates /etc/wireguard/wg0.conf with a fresh keypair on first run.
#   - Enables wg-quick@wg0 (persistent).
#   - Writes /etc/wireguard/server_pub to carry the public key to the admin API.
#   - Does NOT open firewall ports (handled by pbx-firewall.sh).
#
# Idempotent: re-running keeps the existing private key.
set -e
WG_DIR=/etc/wireguard
WG_IF=wg0
WG_PORT=51820
WG_ADDR=10.99.0.1/24

install -d -m 700 "$WG_DIR"

if [ ! -f "$WG_DIR/server_priv" ]; then
    (umask 077 && wg genkey > "$WG_DIR/server_priv")
    wg pubkey < "$WG_DIR/server_priv" > "$WG_DIR/server_pub"
    chmod 600 "$WG_DIR/server_priv"
    chmod 644 "$WG_DIR/server_pub"
fi

PRIV=$(cat "$WG_DIR/server_priv")
if [ ! -f "$WG_DIR/wg0.conf" ]; then
    cat > "$WG_DIR/wg0.conf" <<EOF
# Managed by tenant-admin-api — peers added via 'wg set' at runtime and saved
# periodically via 'wg-quick save wg0'. SaveConfig is off so manual edits win.
[Interface]
PrivateKey = $PRIV
Address    = $WG_ADDR
ListenPort = $WG_PORT
SaveConfig = false
EOF
    chmod 600 "$WG_DIR/wg0.conf"
fi

# Enable IP forwarding (needed so VPN clients reach docker-published ports).
sysctl -w net.ipv4.ip_forward=1 >/dev/null
grep -q "^net.ipv4.ip_forward=1" /etc/sysctl.conf 2>/dev/null \
    || echo "net.ipv4.ip_forward=1" >> /etc/sysctl.conf

systemctl enable --now wg-quick@wg0

# Expose the server public key + endpoint host for the admin API to publish.
install -d -m 755 /etc/pbx
PUBKEY=$(cat "$WG_DIR/server_pub")
cat > /etc/pbx/wg-public.json <<EOF
{
  "server_public_key": "$PUBKEY",
  "endpoint":          "43.240.117.122:$WG_PORT",
  "vpn_subnet":        "10.99.0.0/24",
  "server_vpn_ip":     "10.99.0.1",
  "sip_server":        "10.99.0.1:5060",
  "sip_tls_server":    "10.99.0.1:5061",
  "dns":               "1.1.1.1"
}
EOF
chmod 644 /etc/pbx/wg-public.json

echo "wg0 up:"
wg show "$WG_IF"
