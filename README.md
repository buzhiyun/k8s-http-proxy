# k8s-http-proxy

用一个 LB 端口、通过 URI 路径约定多路复用，把集群内 Service 暴露给内网调用方的轻量网关。
零路由配置：URL 即全部信息。

## URL 约定

```
http://<gateway>/{namespace}/{service}/{port}/{rest...}
```

转发到集群内（短名寻址，由 Pod DNS search 补全）：

```
http://{service}.{namespace}:{port}/{rest...}
```

示例：

```
http://gw.example.intra:8080/stg1/svc-a/8080/api/users
  → svc-a.stg1.svc.cluster.local:8080 收到 GET /api/users
```

- 前三段固定为 namespace、service 名、Service 端口号（`spec.ports[].port`）
- 其余路径与查询参数原样透传；`/ns/svc/port` 恰好三段时转发 `/`
- 同名不同 ns、同名同 ns 不同端口的服务 URL 天然区分
- WebSocket 自动支持（按 `Connection: Upgrade` 头切换无超时通道），业务零配置
- 后端收到的头：`Host` 为后端 FQDN，原始 Host 在 `X-Forwarded-Host`，客户端地址在 `X-Forwarded-For`

## 安全边界

namespace 白名单（fail closed）：白名单外的 namespace 一律 404，配置未加载时拒绝一切。
`/kube-system` 等系统 namespace 不应出现在白名单中。

## 跨域（CORS）控制

`corsAllowOrigins` 控制是否允许浏览器跨域访问网关后的服务：

```json
{
  "allowAll": false,
  "allowNamespaces": ["stg1", "prod"],
  "corsAllowOrigins": ["https://console.example.intra"]
}
```

- **缺省 / 空列表**：不启用，网关不做任何跨域处理，后端自身的 CORS 头原样透传（后端自己决定）
- **具体 Origin 列表**：网关接管——名单内 Origin 的预检（OPTIONS）由网关直接放行应答，实际响应写入 `Access-Control-Allow-Origin`（回显 Origin）与 `Access-Control-Allow-Credentials: true`，并剥离后端冲突的 CORS 头；名单外 Origin 预检返回 403，实际请求虽仍转发但剥离后端放行头，由浏览器拦截（后端无权越过名单放行）
- **`"*"`**：放行任意 Origin，以 `Access-Control-Allow-Origin: *` 回应（按浏览器规范不带凭证）

修改后随白名单一起热加载，无需重启。

## 快速开始（本地）

```sh
go run . -addr :8080 -config ./config.example.json
curl -v http://127.0.0.1:8080/stg1/svc-a/8080/api/users
```

## 配置

JSON 文件（k8s 中以 ConfigMap 挂载，参考 `deploy/k8s.yaml`）：

```json
{
  "allowAll": false,
  "allowNamespaces": ["stg1", "prod"]
}
```

修改 ConfigMap 后约 1 分钟内自动生效（kubelet 卷同步 + 10s 轮询），无需重启。

命令行参数：

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `-addr` | `:8080` | 监听地址 |
| `-config` | `/etc/k8s-http-proxy/config.json` | 配置文件路径 |
| `-config-poll` | `10s` | 配置轮询间隔 |

> DNS 说明：网关以短名 `{svc}.{ns}` 寻址后端，依赖 Pod 的
> `dnsPolicy: ClusterFirst`（k8s 默认）由 resolv.conf 的 search 列表
> 自动补全，因此对任意集群 DNS 域直接可用，无需配置域名。
> 部署清单中请勿修改 Pod 的 dnsPolicy。

## 运维端点

| 路径 | 用途 |
|------|------|
| `/healthz` | 存活探针 |
| `/readyz` | 就绪探针（配置成功加载后 200） |
| `/metrics` | Prometheus 指标（按 ns/svc/port/code 维度的请求数与时延） |

## 部署

```sh
# 构建镜像（按内网 registry 修改 tag）
docker build -t registry.example.internal/k8s-http-proxy:0.1.0 .

# 修改 deploy/k8s.yaml 中的 image 后
kubectl apply -f deploy/k8s.yaml
```

部署为 2 副本无状态 Deployment + LoadBalancer Service，只占用 LB 一个端口。

## 并发能力

- 转发路径流式（32KB 缓冲双向 copy），内存不随 body 大小增长；每连接一个
  goroutine，无 worker 池上限
- 指标热路径无锁（`sync.Map` + 原子计数）
- 对同一后端的空闲连接池为 256 条（`MaxIdleConnsPerHost`），超过的连接
  用完即弃、不阻塞；若单后端持续数千并发，可再调大
- 未做并发上限与限流：内网信任场景下网关不会主动拒绝请求；后端过载时
  表现为延迟上升与 502，而非网关自身故障
- 若压测发现瓶颈，优先排查：连接池参数、节点 fd 上限、CoreDNS QPS

## 测试

```sh
go test ./...
```

覆盖：路径解析与非法输入、前缀剥离、头透传、白名单 fail-closed、
CORS 预检/覆盖/拒绝/透传、DNS NXDOMAIN → 404、WebSocket 升级 echo 往返、配置热加载。
