# 配置参考

完整示例见 [`configs/config.example.yaml`](../configs/config.example.yaml)。

未传 `-config` 时，rosboard 使用当前工作目录的 `./config.yaml`；传入 `-config` 时则严格使用指定路径。两种方式都允许配置文件在首次启动时不存在，网页引导首次保存 RouterOS 设置时会自动创建它。

## 字段说明

| 字段 | 说明 |
| --- | --- |
| `listen_address` | 面板监听地址，默认 `:8080` |
| `data_dir` | SQLite 数据目录 |
| `poll_interval_seconds` | 完整 RouterOS 数据采集间隔，默认 `10` 秒 |
| `realtime_poll_interval_seconds` | 实时概览采集间隔，默认 `1` 秒 |
| `terminal_poll_interval_seconds` | 终端发现、地址与在线状态采集间隔，默认 `5` 秒；终端页当前速率由独立的 1 秒 conntrack 采集更新 |
| `sample_retention_hours` | 历史采样保留时长 |
| `allowed_cidrs` | 允许访问 `/api/*` 的客户端网段 |
| `trusted_proxy_cidrs` | HTTPS 反向代理信任开关；`true` 信任所有代理来源，或填写 CIDR 列表进行来源限制；仅启动配置可设置 |
| `devices[].id` | 设备稳定标识；创建后不应修改 |
| `devices[].name` | 面板中显示的设备名称 |
| `devices[].enabled` | 是否启用该设备；关闭后既不采集状态，也不能管理流量规则和容器 |
| `devices[].monitoring_enabled` | 是否在后台采集状态；`false` 为「仅管理模式」，流量规则、目标库和容器管理仍可使用。旧配置缺省时等同 `enabled` |
| `devices[].routeros.*` | 每台设备的 REST 地址、账号、密码 |
| `devices[].routeros.traffic_scope` / `terminal_scope` | 流量采集接口与终端范围覆盖（强制纳入 / 排除接口或 CIDR）；留空时自动识别 |
| `devices[].container_ssh_port` | 容器镜像 SFTP 传输使用的 SSH 端口，默认 `22` |
| `devices[].container_ssh_host_key` | 首次镜像传输时自动记录的路由器 SSH 主机密钥；之后密钥变化会被拒绝 |
| `devices[].container_transfer` | 可选的专用镜像传输账号（`username` / `password` / `host_key` / `port`）；不填则复用连接账号 |
| `download_proxy_url` | 共享下载代理，用于容器镜像拉取和在线更新下载；在「面板设置 → 维护设置」中配置，支持 HTTP、HTTPS、SOCKS5 |

设备由面板在连接测试通过后写入配置文件，流量采集接口和终端网段默认自动识别，只在识别结果不符合实际拓扑时才需要在设备设置中覆盖。在面板里修改设备、采集范围等设置会热加载生效，一般不需要重启进程。支持 `ROSBOARD_LISTEN_ADDRESS`、`ROSBOARD_PORT` 和 `ROSBOARD_DATA_DIR` 环境变量覆盖（`ROSBOARD_PORT` 只写端口号，如 `9090`；同时设置时 `ROSBOARD_LISTEN_ADDRESS` 优先）。自动创建与后续更新的配置文件权限均为 `0600`。

## HTTPS reverse proxy

rosboard can remain on an internal HTTP listener while Lucky, Caddy, or another
reverse proxy terminates HTTPS. This is a startup-only setting and is not
managed by the panel. The simplest setup is:

```yaml
trusted_proxy_cidrs: true
```

`true` trusts forwarded origin headers from any immediate proxy peer. A request
without `X-Forwarded-Proto` or `X-Forwarded-Host` is treated as a direct
connection and uses its actual scheme and Host, so LAN IP access remains
available even when this switch is enabled. Use it only when port `8080` is
protected by a controlled network path or firewall. Omitting the field or
setting it to `false` preserves direct-connection behavior. Deployments that
can identify a stable proxy source should use the stricter CIDR form instead:

```yaml
trusted_proxy_cidrs:
  - "127.0.0.1/32"
```

The proxy must proxy to `http://127.0.0.1:8080`, preserve the public `Host` or
send a sanitized `X-Forwarded-Host` when it does not preserve the public Host,
and always send a single `X-Forwarded-Proto` value such as `https`. With the
CIDR form, rosboard trusts these forwarded values only when the TCP peer
matches the configured list. With `true`, source-address verification is
intentionally disabled for requests that carry forwarding headers. Once a
forwarding header is present, missing, ambiguous, or malformed forwarded origin
values are rejected because rosboard cannot safely determine the external
scheme otherwise.

If `allowed_cidrs` is non-empty, it must also allow the proxy's source address,
because the API sees the proxy as the direct network peer. After editing the
file, restart rosboard; no 443 listener or certificate is required in
rosboard itself.

流量规则、目标库和容器操作记录**不写在 YAML 中**，而是保存在 SQLite；流量规则由调和引擎下发到 RouterOS。

## 采集与页面刷新

| 层级 | 默认周期 | 控制项 | 作用 |
| --- | --- | --- | --- |
| 完整采集 | 10 秒 | `poll_interval_seconds` | 系统、接口、地址、路由、策略、终端完整快照与接口流量 |
| 概览实时采集 | 1 秒 | `realtime_poll_interval_seconds` | CPU、内存、所选 WAN 接口速率与图表采样 |
| 终端发现采集 | 5 秒 | `terminal_poll_interval_seconds` | DHCP、ARP、IPv6 Neighbor、地址/MAC 关联、在线状态、累计流量与历史 |
| 终端当前速率 | 1 秒 | 固定 | 终端页面可见时仅读取 IPv4/IPv6 conntrack，更新当前上下行速率和连接 |

终端当前速率采集不受上述三个配置项、也不受页面「自动刷新」设置控制；终端页面离开或隐藏约 30 秒后会自动停止。页面刷新设置只控制浏览器读取后端缓存并更新显示：终端列表、终端详情、实时概览以及负载/流量历史遵从所选周期，但流量图在较长窗口下有最短间隔（1 小时 5 秒、6 小时 15 秒、24 小时 30 秒），因为更频繁的读取看不出变化；选择停止后只停止周期读取，立即刷新仍然有效。
