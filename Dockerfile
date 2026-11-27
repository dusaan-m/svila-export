FROM golang:1.26-bookworm AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

RUN go install github.com/a-h/templ/cmd/templ@v0.3.1118

COPY . .

RUN templ generate && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/svila-export ./cmd/server

FROM debian:bookworm-slim

RUN apt-get update && \
    apt-get install -y --no-install-recommends ffmpeg ca-certificates tzdata && \
    rm -rf /var/lib/apt/lists/*

RUN groupadd --system svila && \
    useradd --system --gid svila --home-dir /data --create-home svila && \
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
