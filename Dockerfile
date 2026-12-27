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
# Embed the admin panel into the binary (single-file product);
# the committed placeholder index.html is replaced by the real build.
COPY --from=frontend /app/dist ./cmd/switchyard/dist/
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/switchyard ./cmd/switchyard

FROM alpine:3.21

RUN apk add --no-cache ca-certificates wget \
    && addgroup -g 65532 -S nonroot \
    && adduser -u 65532 -S -G nonroot -h /data nonroot \
    && mkdir -p /data \
    && chown -R 65532:65532 /data

COPY --from=backend /out/switchyard /usr/local/bin/switchyard

USER nonroot

# Thin wrapper around the same single binary: first run generates
# master.key + admin password into the /data volume and prints the
# password once (docker logs). Host is 0.0.0.0 only inside the
# container; publish the port on 127.0.0.1 (see docker-compose.yml).
ENV SWITCHYARD_HOST=0.0.0.0 \
    SWITCHYARD_PORT=3000 \
    SWITCHYARD_DATA_DIR=/data \
    NODE_ENV=production

VOLUME /data

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["wget", "-qO-", "http://127.0.0.1:3000/api/healthcheck"]

EXPOSE 3000

ENTRYPOINT ["/usr/local/bin/switchyard"]
