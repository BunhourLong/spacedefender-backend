# syntax=docker/dockerfile:1
FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
COPY . .
RUN test -z "$(gofmt -l .)" && go vet ./... && go test -count=1 ./... \
    && CGO_ENABLED=0 go build -trimpath -o /out/server .

FROM scratch AS runtime
WORKDIR /app
COPY --from=build /out/server ./server
USER 65532:65532
# HTTPS (room API) on TCP and WebTransport (HTTP/3, QUIC) on UDP share one port.
EXPOSE 8443/tcp 8443/udp
ENTRYPOINT ["/app/server"]
