# 多阶段构建：静态编译 → scratch 运行
# 若需要镜像里有 shell 便于排障，可把基础镜像换成 alpine:3.20。
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway .

FROM scratch
COPY --from=build /out/gateway /gateway
USER 65534:65534
EXPOSE 8080
ENTRYPOINT ["/gateway"]
