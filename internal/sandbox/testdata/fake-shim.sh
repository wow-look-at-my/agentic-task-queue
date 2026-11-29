#!/bin/sh
# Stands in for the shim. It reports what the sandbox looks like, then answers each input line.
if [ "$1" != shim ] || [ "$2" != run ] || [ "$3" != --self ] || [ ! -x "$4" ]; then
	echo "bad arguments: $*" >&2
	exit 64
fi
echo "interfaces: $(ls /sys/class/net | tr '\n' ' ')" >&2
echo "env: $ATQ_TEST" >&2
if wget -q -T 3 -O /dev/null http://1.1.1.1/ 2>/dev/null; then
	echo "network: reachable" >&2
else
	echo "network: none" >&2
fi
while read -r line; do
	case "$line" in
		exit*) exit "${line#exit }" ;;
		sleep)
			echo "sleeping" >&2
			sleep 600
			;;
		*) echo "echo: $line" ;;
	esac
done
exit 0
