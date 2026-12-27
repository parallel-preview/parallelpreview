# The box image for a self-hosted ParallelPreview: Debian 12 with boxd, a virtual display, Chromium,
# Node, Go and Python. Build from the repository root:
#
#   docker build -f box/image/Dockerfile -t parallelpreview/box:latest .
#
# dockerhost runs one container of it per box. There is no systemd: entrypoint.sh starts what boxd needs
# (dnsmasq, Xvfb, Openbox, IBus, the session bus) and then boxd. boxd needs NET_ADMIN for its name wiring.
# There is no Docker inside a self-hosted box.

FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY box ./box
COPY twin ./twin
COPY licenses.sh ./
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/boxd ./box/cmd/boxd \
 && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/boxctl ./box/cmd/boxctl \
 && ./licenses.sh go /out/licenses ./box/cmd/boxd ./box/cmd/boxctl

FROM debian:bookworm-slim
ARG DEBIAN_MIRROR=deb.debian.org
ARG NODE_MAJOR=22
ARG GO_VERSION=1.25.14
ENV DEBIAN_FRONTEND=noninteractive
RUN sed -i "s|deb.debian.org|${DEBIAN_MIRROR}|g" /etc/apt/sources.list.d/debian.sources \
 && apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates curl gnupg git jq dnsmasq dnsutils procps tar gzip xz-utils unzip zip rsync less vim-tiny \
    openssh-client iproute2 iptables socat bash python3 python3-pip python3-venv python-is-python3 build-essential \
    ripgrep locales postgresql-client redis-tools imagemagick \
    xvfb xauth x11-utils x11-xserver-utils xdotool ffmpeg espeak-ng fonts-noto-cjk fonts-noto-color-emoji fonts-liberation fonts-urw-base35 \
    openbox dbus dbus-x11 dunst libnotify-bin ibus ibus-gtk3 ibus-gtk4 \
    chromium chromium-sandbox chromium-l10n \
 && for l in en_US ja_JP ko_KR vi_VN zh_TW; do printf '%s.UTF-8 UTF-8\n' "$l" >> /etc/locale.gen; done && locale-gen \
 && curl -fsSL "https://deb.nodesource.com/setup_${NODE_MAJOR}.x" | bash - \
 && apt-get install -y --no-install-recommends nodejs \
 && corepack enable \
 && ARCH=$(dpkg --print-architecture) \
 && curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" | tar -C /usr/local -xz \
 && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/boxd /out/boxctl /usr/local/bin/
COPY --from=build /out/licenses /usr/share/doc/parallelpreview/licenses
COPY LICENSE /usr/share/doc/parallelpreview/
COPY box/replayrender/assets/LICENSE-rrweb.txt /usr/share/doc/parallelpreview/licenses/
COPY box/image/files/psbx-mark box/image/files/psbx-step /usr/local/bin/
COPY box/image/files/openbox-rc.xml box/image/files/openbox-menu.xml box/image/files/dbus-session.conf /etc/sbx/
COPY box/image/files/profile-sandbox.sh /etc/profile.d/sandbox.sh
COPY box/image/files/chromium-policy.json /etc/chromium/policies/managed/parallelpreview.json
COPY box/image/files/fontconfig-local.conf /etc/fonts/local.conf
COPY box/image/files/psbx-randr-modekeeper.py /usr/local/lib/psbx-randr-modekeeper.py
COPY box/image/entrypoint.sh /usr/local/bin/box-entrypoint.sh
RUN chmod 0755 /usr/local/bin/boxd /usr/local/bin/boxctl /usr/local/bin/psbx-mark /usr/local/bin/psbx-step /usr/local/bin/box-entrypoint.sh \
 && chmod 0644 /etc/profile.d/sandbox.sh \
 && printf 'export PATH="$PATH:/usr/local/go/bin"\n' > /etc/profile.d/go.sh \
 && mkdir -p /etc/sbx /work && touch /etc/sbx/hosts \
 && install -d -m 0755 /opt/psbx/fake-mic \
 && espeak-ng -v en-us -s 150 -w /opt/psbx/fake-mic/en.wav "Hello, this is a voice input test on ParallelPreview. One, two, three." \
 && espeak-ng -v cmn-latn-pinyin -s 150 -w /opt/psbx/fake-mic/zh.wav "你好，這是平行驗收的語音輸入測試。一、二、三。" \
 && chmod 0644 /opt/psbx/fake-mic/en.wav /opt/psbx/fake-mic/zh.wav \
 && test -s /opt/psbx/fake-mic/en.wav && test -s /opt/psbx/fake-mic/zh.wav

ENV DISPLAY=:99 HOME=/root SBX_WORK_DIR=/work SBX_HOSTS=/etc/sbx/hosts SBX_API_PORT=9095 SBX_SCENE_PORT=80 \
    SBX_IDENTITY_FILE=/etc/sbx/identity.json SBX_DNS_RELOAD_CMD="pkill -HUP -x dnsmasq" \
    PATH=/usr/local/go/bin:/root/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
EXPOSE 9095 80
ENTRYPOINT ["/usr/local/bin/box-entrypoint.sh"]
