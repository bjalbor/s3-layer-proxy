# Build
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/s3-layer-proxy ./cmd/s3-layer-proxy \
 && mkdir -p /out/data

# Laufzeit
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/s3-layer-proxy /s3-layer-proxy
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV S3LP_DATA_DIR=/data \
    S3LP_LISTEN=:7070
VOLUME /data
EXPOSE 7070
USER nonroot:nonroot
ENTRYPOINT ["/s3-layer-proxy"]
