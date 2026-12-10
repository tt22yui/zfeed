# syntax=docker/dockerfile:1

# ---- 构建阶段 ----
# 固定构建平台，配合 buildx 做 amd64 / arm64 交叉编译，避免 QEMU 模拟。
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /src

# 先只拷依赖清单，命中缓存后改代码不用重新下载模块
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO_ENABLED=0 保证静态链接，才能塞进 distroless/static
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/zfeed .

# ---- 运行阶段 ----
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/zfeed /zfeed

# 唯一需要持久化的路径
VOLUME ["/data"]
ENV ZFEED_DATA_DIR=/data \
    ZFEED_PORT=9080

EXPOSE 9080

# distroless 没有 shell 和 curl，用二进制自带的探测子命令
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["/zfeed", "-healthcheck"]

USER nonroot:nonroot
ENTRYPOINT ["/zfeed"]
