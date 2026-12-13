FROM golang:alpine AS builder
RUN apk add --no-cache git
WORKDIR /build

COPY go.mod go.sum ./
COPY vendor/ vendor/

COPY . .
ARG VERSION=""
RUN VERSION=${VERSION:-$(git describe --tags --always 2>/dev/null || echo "dev")} && \
    CGO_ENABLED=0 go build -mod=vendor -ldflags="-s -w -X main.version=${VERSION}" -o oxerrand .

FROM alpine:latest
RUN apk add --no-cache ca-certificates tzdata git python3 py3-pip && \
    pip3 install --break-system-packages --no-cache-dir yt-dlp
WORKDIR /app
COPY --from=builder /build/oxerrand .
COPY --from=builder /build/configs/iterate-stopwords.json /app/configs/iterate-stopwords.json
COPY --from=builder /build/configs/furniture-vocab.json /app/configs/furniture-vocab.json
EXPOSE 8890
CMD ["./oxerrand"]
