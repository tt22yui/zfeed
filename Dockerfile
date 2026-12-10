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

# 一个空目录，专门留给运行阶段给 /data 打 nonroot 属主用。
# 运行阶段是 distroless，没有 shell / coreutils，`RUN mkdir` 直接不可用，
# 只能在这里造好再 COPY 过去。
RUN mkdir -p /out/data-empty

# ---- 运行阶段 ----
FROM gcr.io/distroless/static-debian12:nonroot

# VERSION 由 CI 用 --build-arg 传入，值与仓库根的 VERSION 文件一致（release.yml 会先校验）。
# 这里必须再写一份 LABEL：走 build-push-action 推镜像时 metadata-action 会补 label，
# 但「按架构导出 docker load 用 tar」的那次构建是直接调 buildx、不经过 metadata-action，
# 不写在这里的话 tar 包 load 进来后 `docker inspect` 查不到版本。
ARG VERSION=dev
LABEL org.opencontainers.image.title="zfeed" \
      org.opencontainers.image.description="竹简 · 极简、单容器、自托管 RSS 阅读器" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.source="https://github.com/tt22yui/zfeed" \
      org.opencontainers.image.licenses="Apache-2.0"

COPY --from=build /out/zfeed /zfeed

# /data 必须在 VOLUME 之前用 COPY --chown 建出来。
#
# 为什么不能只靠 VOLUME：`VOLUME ["/data"]` 在构建镜像时会把该目录建成 root:root
# 0755；`docker run` 不带 -v 时 Docker 会建匿名卷，并把这个属主一并带过去 → 卷仍是
# root:root。而容器进程是 USER nonroot（65532），启动第一件事是写
# /data/zfeed.lock（main.go → internal/lockfile），open 直接被拒 EACCES，
# 进程 exit 1，容器秒退 —— release 闸门就是这么红的。
# store 里的 MkdirAll 救不了：目录已经存在，MkdirAll 直接返回 nil。
#
# 用数字 65532:65532 而不是 nonroot:nonroot：--chown 的名字形式要在目标镜像里查
# /etc/passwd 解析，distroless 上不经 shell 也未必查得到；65532 是 distroless
# nonroot 用户的固定编号，写死最稳。
COPY --chown=65532:65532 --from=build /out/data-empty /data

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
