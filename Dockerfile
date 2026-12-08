FROM golang:1.26-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

RUN go install github.com/a-h/templ/cmd/templ@v0.3.1118

COPY . .

RUN templ generate && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/svila-export ./cmd/server

FROM alpine:3.21

RUN apk add --no-cache ffmpeg ca-certificates tzdata && \
    addgroup -S svila && \
    adduser -S -G svila -h /data svila && \
    mkdir -p /data/jobs && \
    chown -R svila:svila /data

COPY --from=builder /out/svila-export /usr/local/bin/svila-export

USER svila
WORKDIR /data

ENV PORT=8080 \
    DATA_DIR=/data

VOLUME ["/data"]
EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/svila-export", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/svila-export"]
CMD ["serve"]
