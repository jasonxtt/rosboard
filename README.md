<div align="center">

# rosboard

**面向 RouterOS 的一体化局域网管理面板：状态监控、流量规则、容器管理，装进一个单文件 Go 程序。**

[![Release](https://img.shields.io/github/v/release/jasonxtt/rosboard)](https://github.com/jasonxtt/rosboard/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](go.mod)
![Platform](https://img.shields.io/badge/platform-linux%20amd64%20%7C%20arm64%20%7C%20armv7-lightgrey)

<img src="docs/images/overview-aurora.png" alt="rosboard 系统概览（Aurora UI）" width="900">

</div>

## 这是什么

rosboard 把一台或多台 RouterOS 设备集中到一个适合局域网部署的 Web 面板里：既能看实时运行状态，也能直接管理路由器上的流量规则和容器。它通过 RouterOS REST API 采集和下发配置，面板自身的数据全部保存在本地 SQLite，不依赖任何外部服务。

与纯监控工具不同，rosboard 会直接修改路由器配置——但只动自己创建或明确接管的对象（详见[安全说明](#安全说明)）。

## 核心特性

- **多设备仪表台** —— 所有 RouterOS 设备的健康、流量、终端与告警一页尽览
- **全景监控** —— CPU / 内存 / 存储、接口速率与错误、终端在线状态、连接跟踪，历史趋势最长保留 35 天
- **流量规则** —— 分流出口、直连放行、访问阻断统一在一张按优先级排序的规则表里管理；「谁 → 访问什么 → 怎么处理」可视化编辑，支持每周定时与 IPv4 / IPv6 双栈（[详见下文](#流量规则)）
- **目标库** —— 域名 / IP 列表一处维护、多处引用；内置常见应用预设（GitHub、Google、Telegram、YouTube…），支持远程订阅自动刷新
- **容器管理** —— 在面板里创建、启停、更新、删除 RouterOS 原生容器：仓库拉取或上传镜像归档，可直接导入 `docker run` 命令和 Compose 文件（[详见下文](#容器管理)）
- **仅管理模式** —— 设备可以只用于流量规则和容器管理，不开启后台状态采集；设备与采集设置修改后热加载，无需重启
- **响应式界面** —— Aurora 玻璃拟态 UI，支持浅色 / 深色主题切换，响应式适配桌面与手机
- **在线更新** —— 面板内检查 GitHub Release；supervisor 守护下自动备份、原子替换、健康验证，失败自动回滚

## 更多界面

| 流量规则 | 容器管理 | 创建容器 |
| --- | --- | --- |
| <img src="docs/images/traffic-rules-aurora.png" alt="流量规则"> | <img src="docs/images/containers-aurora.png" alt="容器管理"> | <img src="docs/images/container-editor-aurora.png" alt="创建容器"> |

| 终端监控 | 多设备仪表台 | 目标库 |
| --- | --- | --- |
| <img src="docs/images/terminals-aurora.png" alt="终端监控"> | <img src="docs/images/fleet-aurora.png" alt="多设备仪表台"> | <img src="docs/images/target-library-aurora.png" alt="目标库"> |

## 功能一览

导航分为三部分：

| 分区 | 页面 | 内容 |
| --- | --- | --- |
| 总览 | 仪表台、系统概览 | 多设备健康汇总；单台设备的资源、流量、终端与告警 |
| 状态监控 | 接口、终端、策略统计、DHCP、路由 / 分流、资源、负载历史 | 链路速率与错误、在线终端与连接明细、队列与标记计数、地址池与租约、路由表与分流命中、CPU / 内存 / 硬件 / IRQ、多时间窗负载曲线 |
| 主机设置 | 流量规则（含目标库）、容器管理 | 直接写入 RouterOS 的管理功能 |

### 流量规则

v0.5.0 起，原来分开的「策略路由」和「访问控制」合并为一张统一的**流量规则**表：

- 每条规则描述 **来源**（终端、网段）→ **目标**（目标库中的域名 / IP 列表，或整个互联网）→ **动作**
- 三种动作：**指定出口**（走某条 WAN / 线路）、**直连放行**（按默认路由走）、**阻断**
- 规则按优先级自上而下匹配，命中即止；拖动即可调整优先级
- 支持每周定时窗口（如「周一至周五 20:00–22:00 阻断某应用」）；定时阻断在窗口开始时会切断已有连接
- 阻断整个互联网时自动排除内网 / WG 组网网段，并可按规则指定被阻断的出口接口
- 规则保存在本地 SQLite，由调和引擎编译成 mangle、routing rule、address-list、DNS 等 RouterOS 对象，与现网对账后增量下发；删除规则只清理该规则自己的条目
- 旧版本的策略路由与访问控制数据在升级时自动迁移

### 容器管理

在面板中管理 RouterOS 原生容器（`/container`），不需要登录 WinBox 或手敲命令：

- **镜像来源**：填写公开镜像名，由 rosboard 主机下载、校验架构后通过 SFTP 传到路由器（可配置下载代理）；也可上传 `docker save` 生成的 `.tar` 镜像归档（≤ 1 GiB）
- **快速填表**：粘贴 `docker run` 命令或 Compose 文件，自动转换成创建表单
- **配置**：环境变量、挂载目录（内置路由器 Files 目录浏览与新建）、内存限制、启动命令 / 入口 / 用户 / 工作目录（默认继承镜像）、健康检查；容器通过 VETH 获得独立 IP，直接按容器 IP 访问，不做端口映射
- **存储**：容器运行目录可放在数据盘，没有数据盘时可使用 RouterOS 系统存储
- **日常操作**：启动、停止、重启、查看日志、更新镜像、删除
  - 更新镜像会在新的运行目录导入新镜像后再切换，旧运行目录保留用于回退，挂载数据不受影响
  - 删除容器会一并删除它独占的根文件系统，独立挂载的数据保留；与其他容器或挂载重叠时会拒绝删除
- **接管已有容器**：路由器上原有的容器默认只读预览，明确「接管」后才纳入 rosboard 管理；共享的 VETH、环境变量列表、挂载不会被自动接管

使用前提：RouterOS 已安装 container 软件包并按官方要求启用容器功能（rosboard 不会替你开启）；镜像传输需要路由器的 SSH 服务对 rosboard 可达。首次传输时自动记录路由器 SSH 主机密钥，之后密钥变化会被拒绝。更多细节见[接入 RouterOS](docs/routeros-access.md#transfer-authority-and-existing-accounts)。

## 快速开始

### 使用发布包（推荐）

1. 从 [GitHub Releases](https://github.com/jasonxtt/rosboard/releases) 下载对应架构的压缩包并解压（通用 x86 服务器选 `linux_amd64`；`amd64-v3` 仅限支持 x86-64-v3 的处理器）。
2. 安装为 systemd 服务（示例安装到 `/opt/rosboard`）：

   ```bash
   sudo useradd --system --home /opt/rosboard --shell /usr/sbin/nologin rosboard
   sudo install -d -o rosboard -g rosboard /opt/rosboard
   sudo install -o rosboard -g rosboard -m 0755 ./rosboard /opt/rosboard/rosboard
   sudo install -o root -g root -m 0755 ./rosboard /opt/rosboard/rosboard-supervisor
   sudo curl -fsSL -o /etc/systemd/system/rosboard.service \
     https://raw.githubusercontent.com/jasonxtt/rosboard/main/deploy/rosboard.service
   sudo systemctl daemon-reload && sudo systemctl enable --now rosboard
   ```

3. 打开 `http://<服务器地址>:8080`：先创建管理员账号，再按「快速接入」引导把一段自动生成的脚本粘贴到 RouterOS Terminal，即完成设备接入。首次保存设备时会自动创建 `/opt/rosboard/config.yaml`，无需预先编辑任何配置。

### 使用 Docker

```bash
mkdir -p /opt/rosboard-docker && chown 1000:1000 /opt/rosboard-docker
docker run -d --name rosboard --network host \
  -v /opt/rosboard-docker:/var/lib/rosboard \
  --restart unless-stopped jasonxtt/rosboard:latest
```

推荐宿主网络（你填写的 RouterOS 局域网地址直接可达），桥接网络等其他事项见 [Docker 部署](docs/docker.md)。

### 从源码构建

```bash
cd web && npm ci && npm run build && cd ..
go build -o ./rosboard ./cmd/rosboard
./rosboard   # 默认监听 :8080
```

环境要求：Go 1.26.4（以 `go.mod` 为准）、Node.js 与 npm。

### RouterOS 侧要求

- RouterOS 7 或更高版本；使用 HTTP REST 时需 7.9+
- 快速接入脚本会自动创建 `read,write,test,api,rest-api,ssh,ftp` 权限的专用账号；`ssh` / `ftp` 仅用于 SFTP 镜像传输，无需开启 FTP 服务。旧版本创建的五权限账号可在设备设置的「镜像传输权限与旧账号升级」中生成升级脚本（详见[接入文档](docs/routeros-access.md)）
- 只用监控和流量规则时不需要 SSH；容器镜像传输需要 SSH

### 通过 HTTPS 反向代理访问

rosboard 本身继续监听内部 HTTP 端口，由 Lucky、Caddy 等反向代理负责
HTTPS 证书和公网访问时，可在 rosboard 的启动配置文件中加入：

```yaml
trusted_proxy_cidrs: true
```

这会信任任意直接连接到 rosboard 的来源提交的反代头，用于正确识别反代后的
HTTPS 请求；适合 Caddy 运行在 Docker、rosboard 无法直接看到宿主机地址的
场景。没有反代头的直连请求仍按实际连接的协议和 Host 处理，因此可以同时
使用局域网 IP 直连。使用这个开关前，请通过防火墙或网络策略确保 `8080` 不能
被不可信来源直接访问。省略该字段或设置为 `false`，则保持直连策略。

如果能确定反向代理连接 rosboard 时的来源地址，也可以使用更严格的 CIDR
列表，例如：

```yaml
trusted_proxy_cidrs:
  - "127.0.0.1/32"
```

这里匹配的是 rosboard 实际看到的反向代理直接来源地址，不是浏览器客户端
地址，也不一定是 Docker 宿主机地址。反向代理还必须保留公网 `Host`，或发送
正确的 `X-Forwarded-Host`，并发送单一的 `X-Forwarded-Proto: https`。完整配置
和 Docker/Lucky 示例见[部署与更新](docs/deployment.md#https-reverse-proxy)。

## 工作原理

```mermaid
flowchart LR
    Browser([浏览器]) -->|HTTP| rosboard
    rosboard -->|REST API| RouterOS[RouterOS 设备 ×N]
    rosboard -.->|SFTP 镜像传输| RouterOS
    rosboard --> SQLite[(SQLite)]
```

rosboard 按周期从 RouterOS 采集运行状态；流量规则保存在本地 SQLite，由调和引擎编译为 RouterOS 期望状态后与现网对账、增量下发；容器的创建、更新等写操作带持久化任务记录，中断后可恢复。前端构建产物嵌入 Go 二进制，单进程交付。

## 文档

| 文档 | 内容 |
| --- | --- |
| [接入 RouterOS](docs/routeros-access.md) | 快速接入流程、账号权限模型、版本与 HTTP/HTTPS 要求 |
| [配置参考](docs/configuration.md) | 全部配置字段、环境变量、采集周期与页面刷新行为 |
| [部署与更新](docs/deployment.md) | systemd 部署、supervisor 守护、在线更新原理、升级前备份、发布产物 |
| [Docker 部署](docs/docker.md) | 镜像与标签、网络模式、卷布局、升级方式 |
| [安全说明](docs/security.md) | 安全模型、密码重置、完全重新初始化 |
| [开发指南](docs/development.md) | 开发环境、测试与构建、项目结构 |

## 安全说明

- rosboard 会修改 RouterOS 配置，但**只管理自己创建的对象**：所有写入对象带 `rbs_` 前缀的归属标记，只读对象与人工配置不受影响；已有容器需明确接管后才会被修改
- 快速接入创建的专用账号**没有** `policy`、`sensitive` 等敏感权限，脚本也不会开启 SSH、修改防火墙或开启容器功能；RouterOS 凭据保存在本地 `0600` 权限的 YAML 中，任何接口与导出不回传密码
- 单管理员账号 + 7 天滚动会话 + 登录限流；`/api/*` 与首次初始化页受 `allowed_cidrs` 网段限制
- rosboard 面向可信局域网设计，**不应直接暴露到公网**

更多细节见[安全说明](docs/security.md)。

## 升级提示

- v0.6.0 移除了 MosDNS 应用识别与协议分析功能。首次启动时会**不可逆地**删除相关旧数据表和配置字段（监控、终端、流量规则、容器数据保留）；如需回退到旧版本，必须同时恢复升级前的配置和数据目录备份。详见[部署与更新](docs/deployment.md)。

## 当前限制

- 以 Linux 部署为主，支持 systemd 与 Docker（见 [Docker 部署](docs/docker.md)）
- RouterOS 硬件能力与版本差异可能导致部分健康、IPv6 或策略数据不可用

## License

[MIT](LICENSE)
