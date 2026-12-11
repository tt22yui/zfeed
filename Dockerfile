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

# 一个空目录，留给运行阶段建 /data 用。
# 运行阶段是 distroless，没有 shell / coreutils，`RUN mkdir` 直接不可用，
# 只能在这里造好再 COPY 过去。命名卷首次建卷时会把这里的属主一并带进卷里。
RUN mkdir -p /out/data-empty

# ---- 运行阶段 ----
# 故意用 root 版本：不是要以 root 常驻，而是要在运行期修正宿主目录挂载的属主。
# 降权由程序自己完成（见下方 COPY --chown 上方的说明）。
FROM gcr.io/distroless/static-debian12:latest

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

# /data 仍要在 VOLUME 之前用 COPY --chown 建出来，但它只解决命名卷，不解决宿主目录。
#
# 两种挂载方式，属主来源完全不同：
#   - 命名卷 / 匿名卷（-v zfeed-data:/data，或不带 -v）：Docker 建卷时把镜像里这个
#     目录的属主带进新卷，所以这里的 65532:65532 直接决定了卷的属主，必须保留。
#   - 宿主目录 bind mount（群晖 / 极空间的「文件夹映射」，docker -v /srv/zfeed:/data）：
#     宿主目录整层遮住镜像里的 /data，镜像怎么 chown 都没用 —— 容器看到的是宿主属主，
#     常见是 root 或 NAS 管理员 uid。镜像里把运行用户固定成 nonroot 时，进程连
#     /data/zfeed.lock 都建不出来（O_CREATE 直接 EACCES），容器秒退。
#
# 所以运行阶段不再固定运行用户，而是以 root 启动，由程序在写第一个文件之前
# 自愈：main.go → internal/privilege 检查 /data 属主，不对就递归改成 65532:65532，
# 随后 Setgroups → Setgid → Setuid 到 65532 继续跑。root 只存在于启动那一瞬间，
# HTTP 服务与抓取 worker 始终是 nonroot，distroless 无 shell、单容器单数据卷都不变。
#
# 用数字 65532:65532 而不是 nonroot:nonroot：--chown 的名字形式要在目标镜像里查
# /etc/passwd 解析，distroless 上不经 shell 也未必查得到；65532 是 distroless
# nonroot 用户的固定编号，写死最稳（internal/privilege 用的是同一个数字）。
COPY --chown=65532:65532 --from=build /out/data-empty /data

# 唯一需要持久化的路径
VOLUME ["/data"]
ENV ZFEED_DATA_DIR=/data \
    ZFEED_PORT=9080

EXPOSE 9080

# distroless 没有 shell 和 curl，用二进制自带的探测子命令。
# --start-period=30s：首次在大的宿主目录上做递归 chown 可能要几十秒（机械盘上
# 几千个图标），给 5s 会在自愈还没做完时就判 unhealthy，反而掩盖真实状态。
HEALTHCHECK --interval=30s --timeout=5s --start-period=30s --retries=3 \
    CMD ["/zfeed", "-healthcheck"]

# 这里不固定运行用户：必须以 root 进入程序，才能在写第一个文件之前修正 bind mount
# 的属主，然后由程序自己降权到 65532（见上）。降权靠程序而不是镜像元数据，
# 因为只有运行期才知道宿主目录的真实属主。
ENTRYPOINT ["/zfeed"]
