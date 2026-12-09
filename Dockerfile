FROM node:22-bookworm-slim AS web-builder

WORKDIR /app/web

COPY VERSION /app/VERSION
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./

RUN corepack enable && pnpm install --frozen-lockfile --ignore-scripts

COPY web/ .

RUN pnpm build

FROM golang:1.27.3-alpine AS server-builder

WORKDIR /app/server

RUN apk add --no-cache build-base

COPY server/go.mod server/go.sum ./

RUN go mod download

COPY server/ .

RUN CGO_ENABLED=1 GOOS=linux go build -o /out/fast_ship ./cmd/server

FROM alpine:3.24

WORKDIR /app

# ca-certificates/tzdata 沿用既有需求；git 是代码仓统计采集（INT-250）的
# 运行时依赖：裸克隆 + fetch + 归档导出全靠它（scc 以库形式内嵌，无需额外
# 二进制）。
RUN apk --no-cache add ca-certificates tzdata git

COPY --from=server-builder /out/fast_ship /app/fast_ship
COPY --from=server-builder /app/server/configs /app/configs
COPY --from=web-builder /app/web/dist /app/web

ENV FAST_SHIP_WEB_DIST_DIR=/app/web

RUN mkdir -p /app/data

EXPOSE 4888

CMD ["./fast_ship"]
