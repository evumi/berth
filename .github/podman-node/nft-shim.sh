#!/bin/sh
# CI only. Blacksmith runner kernels have fib for the ip and ip6 families but not for inet
# (CONFIG_NFT_FIB_INET is off), and netavark keeps its rules in an inet table: its
# "fib daddr type local" jump to the host-port DNAT chain fails, so no container could
# publish a port. fib-mark.nft marks local-destination packets in ip/ip6 tables instead, and
# this wrapper rewrites netavark's match into a test of that mark; the meaning is unchanged.
real=$(cat /usr/local/share/berth-ci/nft-real)
if ! "$real" list table ip berth_ci_fib >/dev/null 2>&1; then
	"$real" -f /usr/local/share/berth-ci/fib-mark.nft >/dev/null 2>&1 || true
fi
case " $* " in
*" -f - "* | *" -f /dev/stdin "*)
	sed 's/{"fib":{"result":"type","flags":\["daddr"\]}},"right":"local"/{"\&":[{"meta":{"key":"mark"}},268435456]},"right":268435456/g' |
		"$real" "$@"
	;;
*) exec "$real" "$@" ;;
esac
