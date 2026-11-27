FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# One package at a time and a tight GC keep the build inside a small Docker VM.
RUN CGO_ENABLED=0 GOGC=25 go build -p 1 -trimpath -o /out/ ./cmd/allowance ./cmd/mockprovider

FROM alpine:3.22.8@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
RUN adduser -D -H allowance
COPY --from=build /out/ /usr/local/bin/
USER allowance
ENTRYPOINT ["/usr/local/bin/allowance"]
