# syntax=docker/dockerfile:1

FROM --platform=linux/amd64 golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/javdb-watcher ./cmd/javdb-watcher

FROM --platform=linux/amd64 alpine:3.22
RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 65532 javdb \
 && adduser -S -D -H -u 65532 -G javdb javdb \
 && mkdir -p /etc/javdb-watcher
COPY --from=build /out/javdb-watcher /usr/local/bin/javdb-watcher
USER 65532:65532
EXPOSE 9108
ENTRYPOINT ["/usr/local/bin/javdb-watcher"]
