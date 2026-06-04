# syntax=docker/dockerfile:1

FROM golang:1.26.1-bookworm AS build
WORKDIR /src/relay-go
COPY go.mod ./
RUN go mod download
COPY . ./
RUN CGO_ENABLED=0 go test ./...
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/relay-kernel ./cmd/relay-kernel

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/relay-kernel /usr/local/bin/relay-kernel
ENV RELAY_HOME=/relay-home
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/relay-kernel"]
