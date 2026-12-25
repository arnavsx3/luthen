# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN set -eux; \
    mkdir -p /out/bin; \
    for cmd in orchestrator identity profile orders search keys verifier migrate luthen; do \
      CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "/out/bin/${cmd}" "./cmd/${cmd}"; \
    done

FROM alpine:3.22

RUN apk add --no-cache ca-certificates \
    && addgroup -S -g 10001 luthen \
    && adduser -S -u 10001 -G luthen -H luthen \
    && mkdir -p /app/bin /var/lib/luthen/ledger /var/lib/luthen/blobs /config \
    && chown -R luthen:luthen /app /var/lib/luthen /config

WORKDIR /app
COPY --from=build /out/bin/ /app/bin/
COPY --from=build /src/migrations /app/migrations
COPY --from=build /src/config/policy-manifest.json /config/policy-manifest.json

ENV MIGRATIONS_DIR=/app/migrations
USER luthen

CMD ["/app/bin/luthen"]
