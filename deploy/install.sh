#!/bin/sh
# Install or update GateKeeper on a systemd host. Run as root from the repo root.
set -eu
id gatekeeper >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /var/lib/gatekeeper --shell /usr/sbin/nologin gatekeeper
install -d -o root -g root -m 755 /opt/gatekeeper
install -o root -g root -m 644 app.py app.js app.css index.html releases.json /opt/gatekeeper/
install -d -o root -g gatekeeper -m 750 /etc/gatekeeper
install -d -o gatekeeper -g gatekeeper -m 700 /var/lib/gatekeeper
if [ ! -f /etc/gatekeeper/settings.json ]; then
	install -o root -g gatekeeper -m 640 settings.example.json /etc/gatekeeper/settings.json
	echo "Edit /etc/gatekeeper/settings.json, then set a password:"
	echo "  printf '%s\n' 'PASSWORD' | GK_ETC=/etc/gatekeeper python3 /opt/gatekeeper/app.py set-password"
	echo "  chown root:gatekeeper /etc/gatekeeper/auth.json && chmod 640 /etc/gatekeeper/auth.json && chown -R gatekeeper: /var/lib/gatekeeper"
fi
install -m 644 deploy/gatekeeper.service /etc/systemd/system/gatekeeper.service
systemctl daemon-reload
systemctl enable gatekeeper >/dev/null
systemctl restart gatekeeper
systemctl --no-pager --lines=3 status gatekeeper
