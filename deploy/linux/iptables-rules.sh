#!/bin/sh
# Reference iptables rules for legacy OpenWrt (fw3), Asuswrt-Merlin, or generic Linux side-routers.
# Usage:
#   sh iptables-rules.sh start
#   sh iptables-rules.sh stop
#   ENABLE_HTTPS=1 LAN_IF=br0 sh iptables-rules.sh start
set -e

ACTION="${1:-start}"
LAN_IF="${LAN_IF:-br-lan}"
VIRTUAL_IP="${VIRTUAL_IP:-198.18.254.1}"
ENABLE_HTTPS="${ENABLE_HTTPS:-0}"
CHAIN="BILI_ROUTER_BOOST"

stop_rules() {
    iptables -t nat -D PREROUTING -i "$LAN_IF" -p tcp -j "$CHAIN" 2>/dev/null || true
    iptables -t nat -F "$CHAIN" 2>/dev/null || true
    iptables -t nat -X "$CHAIN" 2>/dev/null || true

    if [ "$ENABLE_HTTPS" = "1" ]; then
        iptables -D FORWARD -i "$LAN_IF" -d "$VIRTUAL_IP" -p udp --dport 443 -j REJECT --reject-with icmp-port-unreachable 2>/dev/null || true
    fi
}

start_rules() {
    stop_rules

    iptables -t nat -N "$CHAIN"
    if [ "$ENABLE_HTTPS" = "1" ]; then
        iptables -t nat -A "$CHAIN" -d "$VIRTUAL_IP" -p tcp --dport 80 -j REDIRECT --to-ports 9080
        iptables -t nat -A "$CHAIN" -d "$VIRTUAL_IP" -p tcp --dport 443 -j REDIRECT --to-ports 9443
        iptables -I FORWARD -i "$LAN_IF" -d "$VIRTUAL_IP" -p udp --dport 443 -j REJECT --reject-with icmp-port-unreachable
    fi

    # Skip private / CGNAT / loopback ranges for public port-80 interception
    for cidr in 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.168.0.0/16; do
        iptables -t nat -A "$CHAIN" -d "$cidr" -j RETURN
    done
    # Redirect remaining public HTTP port 80 traffic to smart HTTP/raw-TCP splice listener
    iptables -t nat -A "$CHAIN" -p tcp --dport 80 -j REDIRECT --to-ports 9080

    iptables -t nat -A PREROUTING -i "$LAN_IF" -p tcp -j "$CHAIN"
}

case "$ACTION" in
    start) start_rules && echo "iptables rules applied (LAN_IF=${LAN_IF}, ENABLE_HTTPS=${ENABLE_HTTPS})." ;;
    stop)  stop_rules && echo "iptables rules removed." ;;
    *)     echo "Usage: $0 {start|stop}" >&2; exit 1 ;;
esac
