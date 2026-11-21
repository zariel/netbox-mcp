# syntax=docker/dockerfile:1
ARG GO_VERSION=1.27

FROM golang:${GO_VERSION}-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/netbox-mcp .

FROM gcr.io/distroless/static-debian13:nonroot
ARG VERSION=dev
ARG VCS_REF=unknown
LABEL org.opencontainers.image.title="netbox-mcp" \
      org.opencontainers.image.description="MCP server for reading and managing NetBox" \
      org.opencontainers.image.source="https://github.com/zariel/netbox-mcp" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${VCS_REF}"

COPY --from=builder /out/netbox-mcp /usr/local/bin/netbox-mcp

USER 65532:65532
EXPOSE 8000
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/netbox-mcp"]
