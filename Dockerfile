FROM golang:1.23-alpine AS builder

WORKDIR /src
ARG VERSION=v0.1.0

COPY go.mod ./
COPY *.go ./
RUN CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=${VERSION}" -o /out/bilibili-router-boost .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
COPY --from=builder /out/bilibili-router-boost /usr/local/bin/bilibili-router-boost

VOLUME ["/etc/bilibili-router-boost"]
EXPOSE 9080 9443 9888

ENTRYPOINT ["/usr/local/bin/bilibili-router-boost"]
CMD ["-http", ":9080", "-https", "", "-admin", ":9888", "-ca-dir", "/etc/bilibili-router-boost", "-concurrency", "24", "-cache-mb", "128"]
