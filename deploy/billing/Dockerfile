# Build the exact archived revision without copying runtime configuration.
FROM golang:1.26.8-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party ./third_party
RUN go mod download
COPY . .
ARG RELEASE
RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOMAXPROCS=2 go build -p 2 -trimpath -buildvcs=false \
    -tags nogui,grpcnotrace -ldflags="-s -w -X main.version=${RELEASE}" -o /out/magpie .

FROM alpine:3.23
COPY --from=build /out/magpie /magpie
COPY --chmod=0555 deploy/billing/start.sh /start.sh
USER 65532:65532
ENTRYPOINT ["/bin/sh", "/start.sh"]
