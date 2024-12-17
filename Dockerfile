# syntax=docker/dockerfile:1
FROM golang:1.22.8 as builder
ARG VERSION
WORKDIR /build

COPY go.mod ./
COPY go.sum ./

RUN go mod download

ADD . .
RUN --mount=type=cache,target=/root/.cache/go-build GOOS=linux go build -trimpath -ldflags "-s -X cmd.Version=$VERSION -X main.Version=$VERSION -linkmode external -extldflags '-static'" -v -o sidecar .
# RUN --mount=type=cache,target=/root/.cache/go-build CGO_ENABLED=0 GOOS=linux go build \
#     -trimpath \
#     -v \
#     -ldflags "-w -s -X 'github.com/AnomalyFi/sidecar/config.Version=$VERSION'" \
#     -o mev-boost .

FROM alpine
WORKDIR /app
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /build/sidecar /app/sidecar
EXPOSE 18550
ENTRYPOINT ["/app/sidecar"]
