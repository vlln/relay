# syntax=docker/dockerfile:1

FROM golang:1.22-bookworm AS build
WORKDIR /src/relay-provider-gateway
COPY go.mod ./
RUN go mod download
COPY . ./
RUN CGO_ENABLED=0 go test ./...
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/relay-provider-gateway ./cmd/relay-provider-gateway

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/relay-provider-gateway /usr/local/bin/relay-provider-gateway
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/relay-provider-gateway"]
