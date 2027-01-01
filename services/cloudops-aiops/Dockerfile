ARG GO_BUILD_IMAGE=harbor-server.jianggan.cn/library/golang:1.23-alpine
FROM ${GO_BUILD_IMAGE} AS builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown
ARG GOPROXY=https://goproxy.cn,direct

WORKDIR /src
COPY go.mod ./
COPY *.go ./
ENV GOPROXY=${GOPROXY}
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.buildTime=${BUILD_TIME}" \
    -o /out/cloudops-aiops .

FROM scratch
# scratch 镜像里没有 /etc/ssl/certs，任何 HTTPS 调用都会
# "x509: certificate signed by unknown authority"。
# 调用外部 LLM 端点必须带 CA 根证书，否则只能走集群内 HTTP。
# golang:alpine 构建层自带 ca-certificates，直接拷过来即可，
# 比换成 alpine 运行镜像更省体积，也不用装包管理器。
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/cloudops-aiops /cloudops-aiops
ENV SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/cloudops-aiops"]
