FROM docker.io/library/golang:1.24-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux \
    go build -trimpath -ldflags="-s -w" \
    -o /out/reddit-media-viewer .

FROM docker.io/library/alpine:3.22

RUN apk add --no-cache ca-certificates \
    && addgroup -S app \
    && adduser -S -G app app

WORKDIR /app

COPY --from=builder /out/reddit-media-viewer /app/server

USER app

ENV PORT=8081

EXPOSE 8081

ENTRYPOINT ["/app/server"]

