# syntax=docker/dockerfile:1
# 多阶段构建：任意有 Docker 的机器上可执行
#   docker build -t resload:1.0.0 .
#   docker build --platform=linux/amd64 -t resload:1.0.1 .         # 海光 C86 / x86_64 节点用 amd64
# 目标节点离线时：docker save resload:1.0.0 | gzip > resload-1.0.0.tar.gz
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS build
ARG TARGETARCH=amd64
ARG TARGETOS=linux
WORKDIR /src
ENV CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOPROXY=https://goproxy.cn,direct
COPY go.mod ./
COPY *.go ./
COPY web ./web
RUN go build -trimpath -ldflags "-s -w" -o /out/resload . \
 && chmod 0755 /out/resload \
 && mkdir -p /out/data && chown 65532:65532 /out/data

# 最终镜像只有 1 个静态二进制（约 9MB）+ 可写数据目录 /data，无任何系统依赖，适合离线内网与麒麟 V10 宿主机
FROM scratch
COPY --from=build --chown=65532:65532 /out/data /data
COPY --from=build /out/resload /app/resload
USER 65532:65532
WORKDIR /data
EXPOSE 9797
ENV TZ=Asia/Shanghai
ENTRYPOINT ["/app/resload"]
CMD ["server"]
