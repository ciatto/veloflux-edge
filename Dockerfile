FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

WORKDIR /src
COPY go.mod ./
COPY main.go ./
COPY main_test.go ./
RUN go test ./... -count=1
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/veloflux-edge .

FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 veloflux \
    && adduser -D -u 10001 -G veloflux veloflux
COPY --from=builder /out/veloflux-edge /veloflux-edge
USER veloflux:veloflux
ENV PORT=8080
CMD ["/veloflux-edge"]
