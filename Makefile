# k8s-http-proxy Makefile
#
# 常用变量:
#   make docker-build REGISTRY=registry.example.internal TAG=0.1.0

REGISTRY ?= registry.example.internal
IMAGE    ?= $(REGISTRY)/k8s-http-proxy
TAG      ?= 0.2.0
BIN      := bin/gateway
KUBECTL  ?= kubectl

.PHONY: help
help: ## 显示帮助
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

.PHONY: build
build: ## 编译到 bin/gateway
	go build -trimpath -ldflags="-s -w" -o $(BIN) .

.PHONY: run
run: ## 本地运行（使用 config.example.json，监听 :8080）
	go run . -addr :8080 -config config.example.json

.PHONY: test
test: ## 跑全部测试（含 -race）
	go test ./... -race -count=1

.PHONY: vet
vet: ## go vet + gofmt 检查
	go vet ./...
	@test -z "$$(gofmt -l .)" || (echo "以下文件未格式化:"; gofmt -l .; exit 1)

.PHONY: fmt
fmt: ## 格式化全部代码
	gofmt -w .

.PHONY: docker-build
docker-build: ## 构建镜像（默认 registry.example.internal/k8s-http-proxy:0.1.0）
	docker build -t $(IMAGE):$(TAG) .

.PHONY: docker-push
docker-push: docker-build ## 推送镜像
	docker push $(IMAGE):$(TAG)

.PHONY: deploy
deploy: ## 部署到集群（deploy/k8s.yaml）
	$(KUBECTL) apply -f deploy/k8s.yaml

.PHONY: undeploy
undeploy: ## 从集群删除
	$(KUBECTL) delete -f deploy/k8s.yaml --ignore-not-found

.PHONY: status
status: ## 查看网关运行状态
	$(KUBECTL) -n http-gateway get pods,svc -o wide
	$(KUBECTL) -n http-gateway get configmap http-gateway-config -o jsonpath='{.data.config\.json}'; echo

.PHONY: logs
logs: ## 跟踪网关日志
	$(KUBECTL) -n http-gateway logs -l app=http-gateway -f --max-log-requests=10

.PHONY: check
check: vet test ## 本地提交前检查（vet + test）

.PHONY: clean
clean: ## 清理构建产物
	rm -rf bin/

.DEFAULT_GOAL := help
