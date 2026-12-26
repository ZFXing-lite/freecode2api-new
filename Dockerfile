# 多阶段构建：产物是单个静态二进制。
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/fc2api ./cmd/fc2api

FROM alpine:3.20
# ca-certificates：出网 HTTPS 必需；tzdata：时区头要与本机一致。
RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -H -u 10001 fc2api && \
    mkdir -p /data && chown fc2api:fc2api /data
COPY --from=build /out/fc2api /usr/local/bin/fc2api
VOLUME ["/data"]
ENV FREECODE2API_HOST=0.0.0.0 \
    FREECODE2API_PORT=10088 \
    FREECODE2API_DATA_PATH=/data/freecode2api-data.json
EXPOSE 10088
USER fc2api
ENTRYPOINT ["/usr/local/bin/fc2api"]
