#!/bin/sh
# Runs beside a service of `cargoforge dev`, in its network namespace: the
# service may connect to its own networks, to DNS and to $ALLOWED (names,
# addresses and ranges), like on CargoForge with the project's outbound rules
# on. Anything else is refused at once.

for ipt in iptables iptables-legacy; do
	$ipt -w -S OUTPUT >/dev/null 2>&1 && break
done
ip6t=ip6tables
[ $ipt = iptables ] || ip6t=ip6tables-legacy

fail() {
	echo "The outbound rules can't be applied here ($1), so this service isn't limited." >&2
	sleep 3600
	exit 1
}

$ipt -w -N cf-allowed 2>/dev/null || $ipt -w -F cf-allowed || fail "$ipt doesn't work"
$ipt -w -N cf-outbound 2>/dev/null || $ipt -w -F cf-outbound
$ipt -w -A cf-outbound -o lo -j ACCEPT
$ipt -w -A cf-outbound -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT || fail "no conntrack"
ip -4 route show scope link | while read -r net _; do
	case $net in */*) $ipt -w -A cf-outbound -d "$net" -j ACCEPT ;; esac
done
$ipt -w -A cf-outbound -p udp --dport 53 -j ACCEPT
$ipt -w -A cf-outbound -p tcp --dport 53 -j ACCEPT
$ipt -w -A cf-outbound -j cf-allowed
# Remembered, so that they can be named below. Not every engine has it.
$ipt -w -A cf-outbound -m recent --name cf_blocked --rdest --set 2>/dev/null
$ipt -w -A cf-outbound -j REJECT --reject-with icmp-admin-prohibited || fail "no REJECT"

# Services have no IPv6 on CargoForge.
if $ip6t -w -N cf-outbound 2>/dev/null; then
	$ip6t -w -A cf-outbound -o lo -j ACCEPT
	$ip6t -w -A cf-outbound -d fe80::/10 -j ACCEPT
	$ip6t -w -A cf-outbound -d ff00::/8 -j ACCEPT
	$ip6t -w -A cf-outbound -d fc00::/7 -j ACCEPT
	$ip6t -w -A cf-outbound -j REJECT 2>/dev/null || $ip6t -w -A cf-outbound -j DROP
	$ip6t -w -I OUTPUT -j cf-outbound
fi

seen=" "
allow() {
	case "$seen" in *" $1 "*) return ;; esac
	$ipt -w -A cf-allowed -d "$1" -j ACCEPT && seen="$seen$1 "
}
resolve() {
	for host in $ALLOWED; do
		case $host in
		*[!0-9./]*)
			for address in $(getent ahosts "$host" | cut -d' ' -f1 | grep -v : | sort -u); do
				allow "$address"
			done
			;;
		*) allow "$host" ;;
		esac
	done
}

# In force before the names are looked up: closed meanwhile, not open.
$ipt -w -I OUTPUT -j cf-outbound
resolve
echo "Outbound connections: only to ${ALLOWED:-the services of this app}."

blocked=/proc/net/xt_recent/cf_blocked
told=" "
round=0
while sleep 2; do
	# The service was restarted or replaced: its network is another one now,
	# which this container's own restart joins.
	[ -n "$(ip -4 -o addr show scope global)" ] || exit 1
	if [ -r $blocked ]; then
		for address in $(sed -n 's/^src=\([0-9.]*\) .*/\1/p' $blocked); do
			case "$told" in *" $address "*) continue ;; esac
			told="$told$address "
			echo "Blocked a connection to $address: it isn't one of the project's outbound hosts (\`cargoforge egress allow HOST\`)." >&2
		done
	fi
	round=$((round + 1))
	[ $((round % 15)) -ne 0 ] || resolve
done
