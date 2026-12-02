# syntax=docker/dockerfile:1.7

FROM golang:1.27.4-alpine AS builder
WORKDIR /src

RUN apk add --no-cache git ca-certificates

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETOS=linux
ARG TARGETARCH=amd64

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/gateway ./cmd/gateway && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/registry ./cmd/registry && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/execution ./cmd/execution && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/review ./cmd/review && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/worker ./cmd/worker && \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/arda-admin ./cmd/admin

FROM alpine:3.21 AS runtime-base
RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -g 65532 -S arda && \
    adduser -u 65532 -S -G arda -H arda
WORKDIR /app

FROM runtime-base AS gateway
COPY --from=builder /out/gateway /usr/local/bin/gateway
USER 65532:65532
EXPOSE 8000
ENTRYPOINT ["/usr/local/bin/gateway"]

FROM runtime-base AS registry
COPY --from=builder /out/registry /usr/local/bin/registry
USER 65532:65532
EXPOSE 8089 50051
ENTRYPOINT ["/usr/local/bin/registry"]

FROM runtime-base AS execution
COPY --from=builder /out/execution /usr/local/bin/execution
USER 65532:65532
EXPOSE 8081
ENTRYPOINT ["/usr/local/bin/execution"]

FROM runtime-base AS review
COPY --from=builder /out/review /usr/local/bin/review
USER 65532:65532
EXPOSE 8082 50052
ENTRYPOINT ["/usr/local/bin/review"]

FROM runtime-base AS worker
COPY --from=builder /out/worker /usr/local/bin/worker
USER 65532:65532
EXPOSE 9091
ENTRYPOINT ["/usr/local/bin/worker"]

FROM runtime-base AS admin
COPY --from=builder /out/arda-admin /usr/local/bin/arda-admin
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/arda-admin"]

FROM migrate/migrate:v4.20.1 AS migrate
COPY --from=runtime-base /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /src/migrations /migrations
USER 65532:65532
