# The server image: the parallelpreview binary (`serve`, and `boxhost` with the docker CLI it uses), the draft
# renderer and the app's built pages. compose.yaml builds and runs it; the box image is box/image/Dockerfile.

# The app's pages: web/ (with the review package it builds from source) as one static site.
FROM node:22-bookworm-slim AS web
WORKDIR /src
COPY package.json package-lock.json ./
COPY packages/review/package.json packages/review/
COPY web/package.json web/
RUN npm ci --no-audit --no-fund
COPY packages/review packages/review
COPY web web
RUN npm run build -w @parallelpreview/web
COPY licenses.sh ./
RUN ./licenses.sh npm /out/licenses

FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/parallelpreview ./cmd/parallelpreview \
 && mkdir -p /out/drafts \
 && cp -r drafts/. /out/drafts/ \
 && ./licenses.sh go /out/licenses ./cmd/parallelpreview

FROM debian:bookworm-slim
WORKDIR /app
# python3, Pillow and fontTools run the draft renderer; chromium-headless-shell takes the drafts' screens.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates tzdata curl python3 python3-pil python3-fonttools chromium-headless-shell \
 && rm -rf /var/lib/apt/lists/*
COPY --from=docker:29-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=build /out/parallelpreview /usr/local/bin/parallelpreview
COPY --from=build /out/drafts /app/drafts
COPY --from=web /src/web/dist /app/web
COPY LICENSE /app/LICENSE
COPY --from=build /out/licenses /app/licenses/go
COPY --from=web /out/licenses /app/licenses/npm
COPY box/replayrender/assets/LICENSE-rrweb.txt /app/licenses/npm/rrweb/LICENSE
COPY server/speech/opencc/LICENSE /app/licenses/opencc/LICENSE
ENV DRAFTS_DIR=/app/drafts DESIGN_RENDER_SCRIPT=/app/drafts/render.py WEB_DIR=/app/web
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/parallelpreview"]
CMD ["serve"]
