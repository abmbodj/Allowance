FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# One package at a time and a tight GC keep the build inside a small Docker VM.
RUN CGO_ENABLED=0 GOGC=25 go build -p 1 -trimpath -o /out/ ./cmd/allowance ./cmd/mockprovider

FROM alpine:3.22
RUN adduser -D -H allowance
COPY --from=build /out/ /usr/local/bin/
USER allowance
ENTRYPOINT ["/usr/local/bin/allowance"]
