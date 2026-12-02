# Build stage (Debian glibc so Tailwind standalone CLI runs natively)
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN make build

# Runtime stage (minimal Alpine with iputils-ping for ICMP probes, CA certs, and tzdata)
FROM alpine:3.22
RUN apk add --no-cache ca-certificates iputils-ping tzdata \
    && mkdir -p /data \
    && chown 65532:65532 /data
COPY --from=build /src/bin/backplane /backplane
USER 65532:65532
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/backplane"]
