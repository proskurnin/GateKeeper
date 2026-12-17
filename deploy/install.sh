#!/bin/sh
# Install or update GateKeeper on a systemd host. Run as root from the repo root
# or from an unpacked release archive. Needs ./gatekeeper: taken from the release
# archive, or built here when Go is installed.
set -eu
if [ ! -x ./gatekeeper ]; then
	if command -v go >/dev/null 2>&1; then
		CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o gatekeeper .
	else
		echo "No ./gatekeeper: download a release archive or install Go to build it" >&2
		exit 1
	fi
fi
id gatekeeper >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /var/lib/gatekeeper --shell /usr/sbin/nologin gatekeeper
install -d -o root -g root -m 755 /opt/gatekeeper
install -o root -g root -m 755 gatekeeper /opt/gatekeeper/gatekeeper
# files of the 1.x Python version: the page is inside the binary now
rm -f /opt/gatekeeper/app.py /opt/gatekeeper/app.js /opt/gatekeeper/app.css /opt/gatekeeper/index.html /opt/gatekeeper/releases.json
install -d -o root -g gatekeeper -m 750 /etc/gatekeeper
install -d -o gatekeeper -g gatekeeper -m 700 /var/lib/gatekeeper
if [ ! -f /etc/gatekeeper/settings.json ]; then
	install -o root -g gatekeeper -m 640 settings.example.json /etc/gatekeeper/settings.json
	echo "Edit /etc/gatekeeper/settings.json, then set a password:"
	echo "  printf '%s\n' 'PASSWORD' | /opt/gatekeeper/gatekeeper set-password"
	echo "  chown root:gatekeeper /etc/gatekeeper/auth.json && chmod 640 /etc/gatekeeper/auth.json && chown -R gatekeeper: /var/lib/gatekeeper"
fi
install -m 644 deploy/gatekeeper.service /etc/systemd/system/gatekeeper.service
systemctl daemon-reload
systemctl enable gatekeeper >/dev/null
systemctl restart gatekeeper
systemctl --no-pager --lines=3 status gatekeeper
