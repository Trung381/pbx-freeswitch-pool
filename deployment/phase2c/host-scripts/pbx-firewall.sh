#!/bin/bash
# PBX host firewall (default-deny). Idempotent. Owns: INPUT->PBX-INPUT, DOCKER-USER, ip6 INPUT.
# Public allow-list: ssh 24700, http/https, SIP 5060, SIP-trunk 5080 (provider IPs only),
# rtpengine 10000-10999/udp, FS rtp 16384-16399/udp, TURN 3478/5349, 49160-49200/udp.
# Everything else from the internet is dropped (incl. custompbx 8080-8082, which nginx proxies via loopback).
set -e
PROVIDERS=("125.212.225.105" "103.69.97.113" "49.213.78.90" "49.213.78.91" "49.213.78.92")  # 49.213.78.90-92: Zalo Cloud Connect
EXT_IF=eth0
SSH_PORT=24700

# ---------- host INPUT (v4) ----------
iptables -N PBX-INPUT 2>/dev/null || true
iptables -F PBX-INPUT
iptables -A PBX-INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
iptables -A PBX-INPUT -i lo -j ACCEPT
iptables -A PBX-INPUT -i docker0 -j ACCEPT
iptables -A PBX-INPUT -i br+ -j ACCEPT
iptables -A PBX-INPUT -p icmp --icmp-type echo-request -m limit --limit 5/s --limit-burst 10 -j ACCEPT
iptables -A PBX-INPUT -p udp --sport 67 --dport 68 -j ACCEPT
# ssh: max 8 new conns / 60s per source
iptables -A PBX-INPUT -p tcp --dport $SSH_PORT -m conntrack --ctstate NEW -m recent --name sshbrute --set
iptables -A PBX-INPUT -p tcp --dport $SSH_PORT -m conntrack --ctstate NEW -m recent --name sshbrute --update --seconds 60 --hitcount 9 -j DROP
iptables -A PBX-INPUT -p tcp --dport $SSH_PORT -j ACCEPT
iptables -A PBX-INPUT -p tcp -m multiport --dports 80,443 -j ACCEPT
# Phase 2i: SIP over TLS (5061/tcp) + WireGuard (51820/udp) + trust wg0.
iptables -A PBX-INPUT -p tcp --dport 5061 -j ACCEPT
iptables -A PBX-INPUT -p udp --dport 51820 -j ACCEPT
iptables -A PBX-INPUT -i wg0 -j ACCEPT
iptables -A PBX-INPUT -p udp --dport 10000:10999 -j ACCEPT
iptables -A PBX-INPUT -j DROP
iptables -C INPUT -j PBX-INPUT 2>/dev/null || iptables -I INPUT 1 -j PBX-INPUT

# ---------- DOCKER-USER (published container ports) ----------
iptables -F DOCKER-USER
iptables -A DOCKER-USER -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN
iptables -A DOCKER-USER ! -i $EXT_IF -s 127.0.0.0/8 -j RETURN
iptables -A DOCKER-USER ! -i $EXT_IF -s 172.16.0.0/12 -j RETURN
iptables -A DOCKER-USER ! -i $EXT_IF -s 10.0.0.0/8 -j RETURN
iptables -A DOCKER-USER -i $EXT_IF -s 10.0.0.0/8 -j DROP
iptables -A DOCKER-USER -i $EXT_IF -s 172.16.0.0/12 -j DROP
iptables -A DOCKER-USER -i $EXT_IF -s 127.0.0.0/8 -j DROP
# 5080 (provider trunks): provider IPs only
for IP in "${PROVIDERS[@]}"; do
  iptables -A DOCKER-USER -i $EXT_IF -s $IP/32 -p udp --dport 5080 -j RETURN
  iptables -A DOCKER-USER -i $EXT_IF -s $IP/32 -p tcp --dport 5080 -j RETURN
done
iptables -A DOCKER-USER -i $EXT_IF -p udp --dport 5080 -j DROP
iptables -A DOCKER-USER -i $EXT_IF -p tcp --dport 5080 -j DROP
# 5060 (clients): per-source flood limit, then allow
iptables -A DOCKER-USER -i $EXT_IF -p udp --dport 5060 -m hashlimit --hashlimit-name sip_udp --hashlimit-mode srcip --hashlimit-above 30/sec --hashlimit-burst 60 -j DROP
iptables -A DOCKER-USER -i $EXT_IF -p tcp --dport 5060 -m connlimit --connlimit-above 30 --connlimit-mask 32 -j REJECT --reject-with tcp-reset
iptables -A DOCKER-USER -i $EXT_IF -p udp --dport 5060 -j RETURN
iptables -A DOCKER-USER -i $EXT_IF -p tcp --dport 5060 -j RETURN
# Phase 2i: SIP TLS via DOCKER-USER (opensips container 5061/tcp).
iptables -A DOCKER-USER -i $EXT_IF -p tcp --dport 5061 -m connlimit --connlimit-above 30 --connlimit-mask 32 -j REJECT --reject-with tcp-reset
iptables -A DOCKER-USER -i $EXT_IF -p tcp --dport 5061 -j RETURN
# Phase 2i: WireGuard-sourced traffic to any published container port is allowed.
iptables -A DOCKER-USER -i wg0 -j RETURN
# media / TURN
iptables -A DOCKER-USER -i $EXT_IF -p udp --dport 16384:16399 -j RETURN
iptables -A DOCKER-USER -i $EXT_IF -p udp -m multiport --dports 3478,49160:49200 -j RETURN
iptables -A DOCKER-USER -i $EXT_IF -p tcp -m multiport --dports 3478,5349 -j RETURN
# default deny for anything else coming from the internet into containers
iptables -A DOCKER-USER -i $EXT_IF -j DROP
iptables -A DOCKER-USER -j RETURN

# ---------- IPv6 ----------
if command -v ip6tables >/dev/null; then
  ip6tables -N PBX-INPUT 2>/dev/null || true
  ip6tables -F PBX-INPUT
  ip6tables -A PBX-INPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
  ip6tables -A PBX-INPUT -i lo -j ACCEPT
  ip6tables -A PBX-INPUT -i docker0 -j ACCEPT
  ip6tables -A PBX-INPUT -i br+ -j ACCEPT
  ip6tables -A PBX-INPUT -p ipv6-icmp -j ACCEPT
  ip6tables -A PBX-INPUT -p tcp -m multiport --dports $SSH_PORT,80,443,5060,5061 -j ACCEPT
  ip6tables -A PBX-INPUT -p udp --dport 5060 -j ACCEPT
  ip6tables -A PBX-INPUT -p udp --dport 10000:10999 -j ACCEPT
  ip6tables -A PBX-INPUT -p udp --sport 547 --dport 546 -j ACCEPT
  ip6tables -A PBX-INPUT -j DROP
  ip6tables -C INPUT -j PBX-INPUT 2>/dev/null || ip6tables -I INPUT 1 -j PBX-INPUT
fi
echo "pbx-firewall applied"
