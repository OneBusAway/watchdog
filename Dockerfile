# Build stage
FROM golang:1.27-bookworm AS builder

WORKDIR /usr/src/app

# pre-copy/cache go.mod for pre-downloading dependencies and only redownloading them in subsequent builds if they change
COPY go.mod go.sum ./
RUN go mod download && go mod verify

ARG VERSION=dev

COPY . .
RUN CGO_ENABLED=0 go build -v -ldflags="-X main.version=${VERSION}" -o . ./cmd/watchdog

# Final stage
FROM debian:bookworm-slim

RUN apt-get update && \
    apt-get install -y ca-certificates tzdata wget

# Add non-root user
RUN addgroup --system watchdog && adduser --system --group --no-create-home watchdog

# Set working directory
WORKDIR /app

# Copy binary from builder
COPY --from=builder /usr/src/app/watchdog .
RUN chown -R watchdog:watchdog /app

# Use non-root user
USER watchdog

# Expose port
EXPOSE 4000

# Set healthcheck
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget --no-verbose --tries=1 --spider http://localhost:4000/v1/healthcheck || exit 1

# Run the application
ENTRYPOINT ["/app/watchdog"]
