# 多阶段构建：产物是一个不依赖任何运行时的静态二进制。
#
# 构建阶段用完整 Go 镜像拉依赖、编译；运行阶段用 distroless/static，
# 镜像体积小、攻击面小，也不会有 glibc 版本问题。

FROM golang:1.25-alpine AS builder

ARG VERSION=dev
ARG GOPROXY=https://goproxy.cn,direct

WORKDIR /src

# 国内网络加速；如在境外构建可去掉
ENV GOPROXY=${GOPROXY} \
    CGO_ENABLED=0 \
    GOOS=linux

# 先只拷 go.mod/go.sum 以最大化利用层缓存
COPY go.mod go.sum* ./
RUN go mod download

COPY . .

RUN go build -trimpath \
      -ldflags "-s -w -X github.com/hdmlgzs/baidu-oss/internal/cli.Version=${VERSION}" \
      -o /out/baidu-oss .


FROM gcr.io/distroless/static-debian12:nonroot

LABEL org.opencontainers.image.title="baidu-oss" \
      org.opencontainers.image.description="把百度网盘文件经 ECS 内网直传阿里云 OSS" \
      org.opencontainers.image.source="https://github.com/hdmlgzs/baidu-oss"

COPY --from=builder /out/baidu-oss /usr/local/bin/baidu-oss

# 配置与状态目录。挂载卷到 /home/nonroot/.baidu-oss 即可持久化令牌与续传状态。
ENV BAIDU_OSS_HOME=/home/nonroot/.baidu-oss
VOLUME ["/home/nonroot/.baidu-oss"]

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/baidu-oss"]
CMD ["--help"]
