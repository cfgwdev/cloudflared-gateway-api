ARG RUNTIME_BASE=gcr.io/distroless/static:nonroot

FROM golang:1.27 AS builder

ARG TARGETARCH

WORKDIR /workspace

COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY . .
RUN --mount=type=cache,target=/go \
  CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH GO111MODULE=on \
  go build -ldflags="-s -w" -o cfgw-proxy ./cmd/proxy

FROM ${RUNTIME_BASE}
LABEL org.opencontainers.image.source=https://github.com/cfgwdev/cloudflared-gateway-api
COPY --from=builder /workspace/cfgw-proxy /usr/bin/cfgw-proxy
USER nonroot:nonroot
EXPOSE 8080 8081
ENTRYPOINT ["cfgw-proxy"]
