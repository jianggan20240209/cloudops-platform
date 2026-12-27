ARG GO_BUILD_IMAGE=harbor-server.jianggan.cn/library/golang:1.23-alpine
FROM ${GO_BUILD_IMAGE} AS builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown
ARG GOPROXY=off

WORKDIR /src
COPY go.mod ./
COPY *.go ./
ENV GOPROXY=${GOPROXY}
# 零第三方依赖，可完全离线构建
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
    -o /out/cloudops-k8s-manager .

FROM scratch
COPY --from=builder /out/cloudops-k8s-manager /cloudops-k8s-manager
# 需要读 ServiceAccount token 与 CA，所以以非 root 但可读挂载的 uid 运行
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/cloudops-k8s-manager"]
