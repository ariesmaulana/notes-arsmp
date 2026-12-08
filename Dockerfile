# ---- Build Stage ----
FROM --platform=$BUILDPLATFORM golang:1.23-alpine AS builder

WORKDIR /src

# Cache dependencies
COPY go.mod go.sum ./
RUN go mod download

# Copy source and embeddable files
COPY . .

# Cross-compile static binary natively on builder platform
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} go build \
    -trimpath \
    -ldflags="-s -w" \
    -o /app/server \
    .

# ---- Final Stage ----
FROM scratch

ENV GOMEMLIMIT=32MiB

COPY --from=builder /app/server /app/server

USER 65532:65532
EXPOSE 8080

ENTRYPOINT ["/app/server"]
CMD ["serve"]
