FROM docker.io/library/golang:1.27 AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/webhook ./cmd/webhook

FROM registry.access.redhat.com/ubi9/ubi-micro:latest
COPY --from=build /out/webhook /usr/local/bin/webhook
USER 1001
ENTRYPOINT ["/usr/local/bin/webhook"]
