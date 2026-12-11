# 构建阶段
FROM golang:1.27.3-alpine AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# 纯 Go 静态编译（modernc SQLite 无 CGO），trimpath + 符号裁剪缩小二进制体积。
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o fast_ship ./cmd/server

# 运行阶段
FROM alpine:3.24
RUN apk --no-cache add ca-certificates tzdata
WORKDIR /app
RUN mkdir -p /app/data
COPY --from=builder /build/fast_ship .
COPY --from=builder /build/configs ./configs
# 镜像默认值，部署侧显式传同名环境变量可覆盖（说明见 docs/internal/database.md）：
# GOGC=25 是温和的低内存 GC 默认；SQLITE_TMPDIR 把 temp_store(FILE) 的排序
# 溢写落点钉在数据卷上（目录由进程启动时补建）。
ENV GOGC=25
ENV SQLITE_TMPDIR=/app/data/tmp
EXPOSE 4888
CMD ["./fast_ship"]
