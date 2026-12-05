FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

WORKDIR /src
COPY go.mod ./
COPY main.go ./
COPY main_test.go ./
RUN go test ./... -count=1
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/veloflux-edge .

FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 veloflux \
    && adduser -D -u 10001 -G veloflux veloflux
COPY --from=builder /out/veloflux-edge /veloflux-edge
USER veloflux:veloflux
ENV PORT=8080
CMD ["/veloflux-edge"]
