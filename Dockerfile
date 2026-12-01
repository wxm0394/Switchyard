FROM node:22-alpine AS frontend

WORKDIR /app
COPY package.json ./
COPY bun.lock* package-lock.json* ./
RUN npm install --no-audit --no-fund

COPY index.html vite.config.ts tsconfig.json ./
COPY src ./src
RUN npm run build

FROM golang:1.26-alpine AS backend

WORKDIR /src/go
COPY go/go.mod go/go.sum ./
RUN go mod download

COPY go/ ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/switchyard ./cmd/switchyard

FROM alpine:3.21

RUN apk add --no-cache ca-certificates wget \
    && addgroup -g 65532 -S nonroot \
    && adduser -u 65532 -S -G nonroot -h /data nonroot \
    && mkdir -p /data /srv/switchyard/dist \
    && chown -R 65532:65532 /data /srv/switchyard

COPY --from=backend /out/switchyard /usr/local/bin/switchyard
COPY --from=frontend /app/dist /srv/switchyard/dist

USER nonroot

ENV SWITCHYARD_HOST=0.0.0.0 \
    SWITCHYARD_PORT=3000 \
    SWITCHYARD_DB_PATH=/data/switchyard.db \
    SWITCHYARD_STATIC_DIR=/srv/switchyard/dist \
    GATEWAY_MASTER_KEY_FILE=/data/master.key \
    NODE_ENV=production

VOLUME /data

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["wget", "-qO-", "http://127.0.0.1:3000/api/healthcheck"]

EXPOSE 3000

ENTRYPOINT ["/usr/local/bin/switchyard"]
