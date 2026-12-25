# 开发指南

## 技术架构

| 层级 | 技术 |
| --- | --- |
| 后端 | Go、`net/http`、RouterOS REST API |
| 数据 | SQLite（`modernc.org/sqlite`，无需 CGO） |
| 前端 | React、TypeScript、Vite、uPlot |
| 交付 | 前端静态资源嵌入 Go 二进制，单进程运行 |

## 开发环境

先启动 Go 后端，再在另一个终端启动 Vite 开发服务器：

```bash
go run ./cmd/rosboard
```

```bash
cd web
npm ci
npm run dev
```

前端开发使用 `npm --prefix web install`，执行 `npm --prefix web test`、`npm --prefix web run lint`、`npm --prefix web run build` 和 `npm --prefix web run check:ui-build`。开发 API 默认代理本地 `127.0.0.1:8090`；可用 `ROSBOARD_DEV_PROXY` 指定隔离后端。

提交前可运行：

```bash
go test ./...
cd web
npm run lint
npm run build
```

## 构建与运行

生产构建必须先生成前端资源，再编译 Go 二进制：

```bash
cd web
npm ci
npm run build
cd ..
go build -o ./rosboard ./cmd/rosboard
```

本机可使用仓库中的启动脚本：

```bash
./scripts/run-local.sh
```

该脚本使用仓库根目录已忽略的 `config.yaml`；首次保存设备时自动创建该文件，且不会从环境或历史记录中提取凭据。

## 项目结构

```text
cmd/rosboard/            程序入口（serve / supervise / admin reset-password / version）
configs/                 配置示例
deploy/                  systemd 服务文件
docs/                    使用文档与界面截图
internal/api/            HTTP API 与静态页面服务
internal/config/         配置加载、校验与保存
internal/routeros/       RouterOS REST API 客户端
internal/service/        采集、关联、热加载与业务逻辑
internal/policy/         分流目标源解析（Clash YAML / 域名 / IP / 远程订阅）
internal/policyv2/       统一流量规则模型、RouterOS 编译器与调和引擎
internal/accesscontrol/  阻断与定时窗口的底层模型（被流量规则复用）
internal/containers/     RouterOS 原生容器读取、创建 / 更新 / 删除、Compose 与 docker run 导入
internal/imagepull/      在 rosboard 主机上下载并校验镜像仓库镜像
internal/downloadnet/    共享下载代理（镜像拉取与在线更新）
internal/diagnostics/    诊断信息导出
internal/auth/           管理员账号、会话与登录限流
internal/ownership/      写入对象的 rbs_ 归属命名空间
internal/subject/        规则来源（终端、网段）抽象
internal/applicationpreset/ 内置应用预设目录
internal/update/         在线更新与 supervisor 守护协议
internal/store/          SQLite 持久化
internal/ui/             嵌入 Go 二进制的前端构建产物
web/                     React + TypeScript 前端源码（Aurora UI）
```

## 更新应用预设目录

预设的规则在使用时才从上游读取，仓库里只保存目录 `internal/applicationpreset/catalog.json`。域名规则优先使用 [MetaCubeX/meta-rules-dat](https://github.com/MetaCubeX/meta-rules-dat)，没有对应列表或内容明显不全时使用 [blackmatrix7/ios_rule_script](https://github.com/blackmatrix7/ios_rule_script)。上游新增或改名后重新生成：

```bash
git clone --depth 1 -b meta https://github.com/MetaCubeX/meta-rules-dat.git /tmp/meta-rules-dat
git clone --depth 1 https://github.com/blackmatrix7/ios_rule_script.git /tmp/ios_rule_script
go run ./tools -meta /tmp/meta-rules-dat -bm7 /tmp/ios_rule_script
```

名称不同的对应关系写在 `tools/generate_application_catalog.go` 的 `metaNameByID`。

## 发布

发布流程见[部署与更新](deployment.md#发布版本)。
