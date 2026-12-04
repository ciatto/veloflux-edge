FROM golang:1.24-alpine@sha256:8bee1901f1e530bfb4a7850aa7a479d17ae3a18beb6e09064ed54cfd245b7191 AS builder

WORKDIR /src
COPY go.mod ./
COPY main.go ./
COPY main_test.go ./
RUN go test ./... -count=1
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/veloflux-edge .

FROM alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 veloflux \
    && adduser -D -u 10001 -G veloflux veloflux
COPY --from=builder /out/veloflux-edge /veloflux-edge
USER veloflux:veloflux
ENV PORT=8080
CMD ["/veloflux-edge"]
