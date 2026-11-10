# k8s-http-proxy 项目计划

## 1. 背景与目标

集群内存在一批 HTTP 服务（含 WebSocket），原先仅集群内使用；现需暴露给内网其他系统/集群调用。
约束：负载均衡可暴露端口有限，无法一个服务一个端口。

**目标：用一个 LB 端口，通过 URI 路径约定多路复用，把请求转发到集群内对应的 Service，零路由配置。**

- 一个网关进程监听单端口（如 8080）
- 路由完全由 URL 前缀约定驱动：`/{namespace}/{service}/{port}/...`
- 完整支持 WebSocket / 长连接（自动检测，无需配置）
- 多副本无状态部署

**非目标（本期不做）：** 认证鉴权、限流、灰度。内网纯转发场景不需要。

## 2. 架构

```
内网调用方
    │  http://gw.example.intra:8080/stg1/svc-a/8080/api/users
    ▼
  LB（唯一新增端口 8080）
    ▼
┌──────────────────────────────────────────────┐
│  gateway Deployment（2 副本，集群内，无状态）    │
│                                              │
│  解析 URL 前三段 → ns=stg1 svc=svc-a port=8080 │
│  校验格式合法 → ReverseProxy 转发               │
│  （可选：namespace / service 白名单过滤）        │
└──────────────────────────────────────────────┘
    │  http://svc-a.stg1.svc.cluster.local:8080/api/users
    ▼
  目标 Service / Pod
```

## 3. 路由设计：约定式，零配置

**核心规则（唯一且机械）：**

```
http://gw:8080/{namespace}/{service}/{port}/{rest...}
                    │         │        │
                    ▼         ▼        ▼
        http://{service}.{namespace}.svc.cluster.local:{port}/{rest...}
```

- 前三段**固定**为 namespace、service 名、端口号，之后的部分原样透传给后端
- 例：`http://gw:8080/stg1/svc-a/8080/api/users` → `svc-a.stg1:8080` 收到 `GET /api/users`
- 同名不同 ns 的服务、同名同 ns 不同端口的服务，URL 天然区分，**不存在冲突问题**
- 恰好三段无剩余路径时（`.../svc-a/8080`）→ 转发 `/`

**格式校验（安全边界）：**

- namespace / service 段必须匹配 k8s DNS 名规范 `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`，port 为 1–65535 整数
- 校验不过返回 400，**绝不**把未校验的路径片段拼进 DNS 名或 URL（防路径注入 / 穿越类问题）

**暴露边界（需决策，见第 6 节）：**

约定式 = 默认暴露全集群所有 Service 的所有 HTTP 端口。若需收口，支持可选白名单（只放行指定 namespace，或指定 ns/svc 组合），以 ConfigMap 配置、热加载。

**预留扩展（本期不做）：**

- override 层：个别后端需要收到**完整原始路径**（后端自身托管在子路径下，不能 strip 前三段）时，按 `ns/svc:port` 精确匹配的小配置；以及个别短前缀映射（`/user` → `ns-a/user-api:8080`）。纯约定覆盖不了的少数场景

## 4. 技术要点与风险

| 点 | 说明 |
|----|------|
| WebSocket | `httputil.ReverseProxy` 自 Go 1.12 起原生处理 `Upgrade: websocket` / 101 协议切换。**自动检测**：请求带 `Connection: Upgrade` 头 → 走无超时 Transport；普通请求 → 默认 Transport（60s 空闲回收）。业务方零配置 |
| 头部处理 | 自动追加 `X-Forwarded-For` / `X-Forwarded-Proto`；`Host` 重写为后端 FQDN（保留原值在 `X-Forwarded-Host`，供后端做 cookie domain / 回调 URL） |
| 后端不存在 | Service 名不存在 / 无该端口 → 集群 DNS 返回 NXDOMAIN → 网关返回 404（带说明），单条目标故障不影响网关与其他路由 |
| 后端故障 | ReverseProxy 默认行为：后端挂了该请求 502，网关不死 |
| DNS | 网关 Pod 内直接用 CoreDNS；每次请求实时解析，Service 变化天然跟随，无需 watch / informer / RBAC |
| 双副本 | 无状态，随意扩缩，LB 直连 Service |
| 客户端 IP | 经 LB 后需确认其传递 `X-Forwarded-For` 的行为，网关透传并追加 |

## 5. 实施步骤

| 阶段 | 内容 | 产出 | 预估 |
|------|------|------|------|
| **P1 核心代理** | Go 项目骨架；三段式解析 + 格式校验；ReverseProxy 转发（双 Transport、头处理）；404/502 兜底页 | 可本地 `go run` 的网关 | 1 天 |
| **P2 部署形态** | Dockerfile（多阶段构建）；Deployment + LoadBalancer Service；可选白名单 ConfigMap；就绪探针 | 一条 `kubectl apply` 可部署的完整清单 | 0.5 天 |
| **P3 可观测** | 结构化访问日志（目标 ns/svc/port、status、耗时）；`/metrics` Prometheus 指标 | 排障时一条日志定位到目标 | 0.5 天 |
| **P4 验证** | 集群联调：普通 HTTP、流式、WebSocket 长连接（断线重连）、同名/跨 ns/多端口服务、后端滚动更新不断流 | 验证清单全绿 + README（调用方接入文档：URL 拼接规则一页纸） | 1 天 |

总计约 **3 个工作日**（较路由表方案省去配置解析 / 校验 / 热加载）。

## 6. 待确认的决策点

1. ~~暴露边界~~ **已定：namespace 白名单**——只放行显式列出的业务 namespace（如 stg1、prod），新增 ns 需改一次配置热加载。白名单以 ConfigMap 配置（P2 实现，约半天）；URL 目标 ns 不在白名单内 → 404
2. **HTTP or HTTPS**：内网纯转发建议先纯 HTTP；若 LB 前端已有 TLS 终结则网关保持 HTTP
3. **port 段的形式**：URL 中用数字端口（如 `8080`）。若部分 Service 端口号难记，后续可扩展支持端口名（如 `http`、`grpc`），本期不做

## 7. 替代方案（已评估，不采用）

- **显式路由表 ConfigMap**：前一版方案。控制面收口强，但每个服务要配一遍、要维护热加载；约定式路由下无必要
- **Service 注解自动发现 / Ingress 资源监听**：需 RBAC + informer，复杂度更高；约定式路由下加注解都已多余（URL 即全部信息）
- **nginx-ingress / traefik / APISIX**：为一个纯转发需求引入整套 controller / 控制面，过重
