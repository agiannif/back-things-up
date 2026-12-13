#!/bin/sh
# Entrypoint for the fake bunhost: starts dockerd in the background, waits until it
# answers, then runs sshd in the foreground as the container's main process.
set -eu

dockerd --storage-driver=vfs >/var/log/dockerd.log 2>&1 &

tries=0
until docker info >/dev/null 2>&1; do
	tries=$((tries + 1))
	if [ "$tries" -ge 60 ]; then
		echo "entrypoint: dockerd did not come up; /var/log/dockerd.log:" >&2
		cat /var/log/dockerd.log >&2
		exit 1
	fi
	sleep 1
done

exec /usr/sbin/sshd -D -e
