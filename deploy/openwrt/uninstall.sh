#!/bin/sh
set -e

/etc/init.d/bilibili-router-boost stop 2>/dev/null || true
/etc/init.d/bilibili-router-boost disable 2>/dev/null || true
rm -f /usr/share/nftables.d/ruleset-post/99-bilibili-router-boost.nft
nft delete table inet bilibili_router_boost 2>/dev/null || true
rm -f /etc/init.d/bilibili-router-boost /usr/bin/bilibili-router-boost

if [ -f /etc/dnsmasq.d/99-bilibili-router-boost.conf ]; then
    rm -f /etc/dnsmasq.d/99-bilibili-router-boost.conf
    /etc/init.d/dnsmasq restart 2>/dev/null || true
fi

echo "Bilibili Router Boost removed."
echo "Note: if you added rules in AdGuardHome, remember to remove the Bilibili Router Boost block from Custom Filtering Rules."
echo "Note: CA files in /etc/bilibili-router-boost were kept (delete manually if no longer needed)."
