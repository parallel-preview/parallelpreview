export PATH=/usr/local/go/bin:/root/go/bin:$PATH
export GOPATH=/root/go
export BROWSER=none
export DISPLAY=:99
export NPM_CONFIG_UPDATE_NOTIFIER=false
# Session bus for the virtual display (sbx-dbus.service): Electron system notifications and Chromium's D-Bus at startup use it.
export DBUS_SESSION_BUS_ADDRESS=unix:path=/run/sbx-dbus/bus
