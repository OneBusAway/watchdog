# Build from the repository root:
#   docker build -f tools/feedsim/Dockerfile .
FROM golang:1.27-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY tools/feedsim ./tools/feedsim
RUN CGO_ENABLED=0 go build -o /feedsim ./tools/feedsim

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=builder /feedsim /feedsim
COPY tools/feedsim/scenarios /scenarios
EXPOSE 8080
ENTRYPOINT ["/feedsim", "-addr", ":8080", "-scenarios", "/scenarios"]
